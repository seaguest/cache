package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type record struct {
	Value      json.RawMessage `json:"value"`
	FreshUntil int64           `json:"fresh_until"`
	Nil        bool            `json:"nil,omitempty"`
}

// encodeRecord returns the Redis record and the encoded value it carries.
func encodeRecord(value any, freshUntil time.Time) (body, payload []byte, err error) {
	if message, ok := value.(proto.Message); ok {
		payload, err = protojson.Marshal(message)
	} else {
		source := value
		if v := reflect.ValueOf(value); v.IsValid() && v.Kind() != reflect.Pointer {
			// Addressable, so MarshalJSON with a pointer receiver is used.
			p := reflect.New(v.Type())
			p.Elem().Set(v)
			source = p.Interface()
		}
		payload, err = json.Marshal(source)
	}
	if err != nil {
		return nil, nil, err
	}
	r := record{Value: payload, Nil: value == nil}
	if !freshUntil.IsZero() {
		r.FreshUntil = freshUntil.UnixMilli()
	}
	body, err = json.Marshal(r)
	return body, payload, err
}

func normalizeValue(value any) any {
	if value == nil {
		return nil
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
		if v.IsNil() {
			return nil
		}
	}
	if v.Kind() == reflect.Struct {
		ptr := reflect.New(v.Type())
		if _, ok := ptr.Interface().(proto.Message); ok {
			ptr.Elem().Set(v)
			return ptr.Interface()
		}
	}
	return value
}

func decodeEntry(body []byte, pttl int64, start time.Time, target reflect.Type) (*entry, error) {
	var raw record
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidRecord, err)
	}
	if raw.Value == nil || (raw.Nil && string(raw.Value) != "null") {
		return nil, errInvalidRecord
	}
	var value any
	if !raw.Nil {
		var err error
		if value, err = decodeValue(raw.Value, target); err != nil {
			return nil, err
		}
	}
	e := &entry{value: value, size: len(body)}
	if raw.FreshUntil != 0 {
		e.freshUntil = time.UnixMilli(raw.FreshUntil)
	}
	if pttl >= 0 {
		e.serveUntil = start.Add(time.Duration(pttl) * time.Millisecond)
	} else if pttl == -1 {
		if raw.FreshUntil != 0 {
			return nil, errors.New("cache: expiring entry has no Redis expiry")
		}
		e.freshUntil = start.Add(time.Minute)
		e.serveUntil = e.freshUntil
	} else {
		return nil, redis.Nil
	}
	if !e.serveUntil.IsZero() && (e.freshUntil.IsZero() || e.freshUntil.After(e.serveUntil)) {
		e.freshUntil = e.serveUntil
	}
	return e, nil
}

// decodeValue decodes the encoded value of a record as target.
func decodeValue(data []byte, target reflect.Type) (any, error) {
	dst := reflect.New(target)
	if message, ok := dst.Interface().(proto.Message); ok {
		if err := protojson.Unmarshal(data, message); err != nil {
			return nil, err
		}
		return message, nil
	}
	if target.Kind() == reflect.Pointer {
		fresh := reflect.New(target.Elem())
		if message, ok := fresh.Interface().(proto.Message); ok {
			if err := protojson.Unmarshal(data, message); err != nil {
				return nil, err
			}
			dst.Elem().Set(fresh)
			return dst.Elem().Interface(), nil
		}
	}
	if err := json.Unmarshal(data, dst.Interface()); err != nil {
		return nil, err
	}
	return dst.Elem().Interface(), nil
}

var errInvalidRecord = errors.New("cache: invalid record")
