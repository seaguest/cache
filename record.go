package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/gomodule/redigo/redis"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type record struct {
	Value      json.RawMessage `json:"value"`
	FreshUntil int64           `json:"fresh_until"`
	Nil        bool            `json:"nil,omitempty"`
}

func encodeRecord(value any, freshUntil time.Time) ([]byte, error) {
	r := record{Nil: nilValue(value)}
	if !freshUntil.IsZero() {
		r.FreshUntil = freshUntil.UnixMilli()
	}
	var err error
	if r.Nil {
		r.Value = json.RawMessage("null")
	} else if message, ok := value.(proto.Message); ok {
		r.Value, err = protojson.Marshal(message)
	} else {
		r.Value, err = json.Marshal(value)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

func normalizeValue(value any) any {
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
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
		return v.IsNil()
	}
	return false
}

func decodeEntry(body []byte, pttl int64, start time.Time, target reflect.Type) (*entry, error) {
	var raw record
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidRecord, err)
	}
	if raw.Value == nil || (raw.Nil && string(raw.Value) != "null") {
		return nil, errInvalidRecord
	}
	dst := reflect.New(target)
	if !raw.Nil {
		if message, ok := dst.Interface().(proto.Message); ok {
			if err := protojson.Unmarshal(raw.Value, message); err != nil {
				return nil, err
			}
		} else if target.Kind() == reflect.Pointer {
			fresh := reflect.New(target.Elem())
			if message, ok := fresh.Interface().(proto.Message); ok {
				if err := protojson.Unmarshal(raw.Value, message); err != nil {
					return nil, err
				}
				dst.Elem().Set(fresh)
			} else if err := json.Unmarshal(raw.Value, dst.Interface()); err != nil {
				return nil, err
			}
		} else if err := json.Unmarshal(raw.Value, dst.Interface()); err != nil {
			return nil, err
		}
	}
	var value any = dst.Elem().Interface()
	if _, ok := dst.Interface().(proto.Message); ok {
		value = dst.Interface()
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
		return nil, redis.ErrNil
	}
	if !e.serveUntil.IsZero() && (e.freshUntil.IsZero() || e.freshUntil.After(e.serveUntil)) {
		e.freshUntil = e.serveUntil
	}
	return e, nil
}

var errInvalidRecord = errors.New("cache: invalid record")
