package cache

import (
	"encoding/json"
	"errors"

	"github.com/gomodule/redigo/redis"
	"reflect"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Item is the v1 Redis wire envelope.
type Item struct {
	Object   interface{} `json:"object"`    // object
	Size     int         `json:"size"`      // Legacy metadata; may be zero.
	ExpireAt int64       `json:"expire_at"` // data expiration timestamp. in milliseconds.
}

func newItem(v interface{}, ttl time.Duration) *Item {
	var expiredAt int64
	if ttl > 0 {
		expiredAt = time.Now().Add(ttl).UnixMilli()
	}

	return &Item{
		Object:   v,
		ExpireAt: expiredAt,
	}
}

// Expired reports whether the freshness deadline has passed.
func (it *Item) Expired() bool {
	return it.ExpireAt != 0 && it.ExpireAt <= time.Now().UnixMilli()
}

// MarshalJSON encodes Object using JSON or ProtoJSON.
func (i *Item) MarshalJSON() ([]byte, error) { return marshalItem(i, false) }

func marshalItem(i *Item, valueNil bool) ([]byte, error) {
	type Alias Item
	obj := struct {
		Object   json.RawMessage `json:"object"`
		NilValue bool            `json:"value_nil,omitempty"`
		*Alias
	}{
		Alias:    (*Alias)(i),
		NilValue: valueNil,
	}

	var err error
	isNil := nilValue(i.Object)
	if isNil {
		obj.Object = json.RawMessage("null")
	} else if pm, ok := i.Object.(proto.Message); ok {
		obj.Object, err = protojson.Marshal(pm)
	} else {
		obj.Object, err = json.Marshal(i.Object)
	}

	if err != nil {
		return nil, err
	}
	return json.Marshal(obj)
}

// UnmarshalJSON decodes Object into the destination already held by Item.
func (i *Item) UnmarshalJSON(data []byte) error {
	type Alias Item
	aux := &struct {
		Object json.RawMessage `json:"object"`
		*Alias
	}{
		Alias: (*Alias)(i),
	}

	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	// Decode Protobuf values with their JSON mapping.
	if pm, ok := i.Object.(proto.Message); ok {
		if err := protojson.Unmarshal(aux.Object, pm); err != nil {
			return err
		}
		i.Object = pm
		return nil
	}
	return json.Unmarshal(aux.Object, i.Object)
}

func wireValue(value any) any {
	if value == nil {
		return nil
	}
	v := reflect.ValueOf(value)
	if v.Kind() == reflect.Struct {
		ptr := reflect.New(v.Type())
		if _, ok := ptr.Interface().(proto.Message); ok {
			ptr.Elem().Set(v)
			return ptr.Interface()
		}
	}
	return value
}

func nilValue(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface:
		return v.IsNil()
	}
	return false
}

func protoNullTarget(target reflect.Type) bool {
	if target.Kind() == reflect.Ptr {
		target = target.Elem()
	}
	msg, ok := reflect.New(target).Interface().(proto.Message)
	return ok && protojson.Unmarshal([]byte("null"), msg) == nil
}

func decodeEntry(body []byte, pttl int64, start time.Time, target reflect.Type) (*entry, error) {
	var raw struct {
		Object   json.RawMessage `json:"object"`
		ExpireAt int64           `json:"expire_at"`
		NilValue bool            `json:"value_nil"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	if raw.Object == nil {
		return nil, errors.New("cache: missing object")
	}
	dst := reflect.New(target)
	if string(raw.Object) == "null" && raw.NilValue {
		// The zero destination preserves a nil pointer, map or slice.
	} else if msg, ok := dst.Interface().(proto.Message); ok {
		if err := protojson.Unmarshal(raw.Object, msg); err != nil && string(raw.Object) != "null" {
			return nil, err
		}
	} else if target.Kind() == reflect.Ptr {
		fresh := reflect.New(target.Elem())
		if msg, ok := fresh.Interface().(proto.Message); ok {
			if err := protojson.Unmarshal(raw.Object, msg); err == nil {
				dst.Elem().Set(fresh)
			} else if string(raw.Object) != "null" {
				return nil, err
			}
		} else if err := json.Unmarshal(raw.Object, dst.Interface()); err != nil {
			return nil, err
		}
	} else if err := json.Unmarshal(raw.Object, dst.Interface()); err != nil {
		return nil, err
	}

	var value any = dst.Elem().Interface()
	if _, ok := dst.Interface().(proto.Message); ok {
		value = dst.Interface()
	}

	e := &entry{value: value, size: len(body)}
	if raw.ExpireAt != 0 {
		e.freshUntil = time.UnixMilli(raw.ExpireAt)
	}
	if pttl >= 0 {
		e.serveUntil = start.Add(time.Duration(pttl) * time.Millisecond)
	} else if pttl == -1 {
		if raw.ExpireAt != 0 {
			return nil, errors.New("cache: expiring entry has no Redis expiry")
		}
		e.freshUntil = start.Add(time.Minute)
		e.serveUntil = e.freshUntil
	} else {
		return nil, redis.ErrNil
	}
	if !e.serveUntil.IsZero() && (e.freshUntil.IsZero() || e.freshUntil.After(e.serveUntil)) {
		e.freshUntil = e.serveUntil
	}
	return e, nil
}

type entryDecodeError struct {
	err     error
	corrupt bool
}

func (e entryDecodeError) Error() string { return e.err.Error() }
func (e entryDecodeError) Unwrap() error { return e.err }

func classifyDecodeError(body []byte, err error) entryDecodeError {
	var envelope struct {
		Object json.RawMessage `json:"object"`
	}
	structural := json.Unmarshal(body, &envelope) != nil || envelope.Object == nil
	return entryDecodeError{err: err, corrupt: structural}
}
