package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var protoMessage = reflect.TypeFor[proto.Message]()

type record struct {
	Value      json.RawMessage `json:"value"`
	FreshUntil int64           `json:"fresh_until"`
	Nil        bool            `json:"nil,omitempty"`
}

// encodeRecord returns the Redis record and the encoded value it carries.
func encodeRecord(value any, freshUntil time.Time) (body, payload []byte, err error) {
	null := isNil(value)
	if null {
		value = nil
	}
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
	r := record{Value: payload, Nil: null}
	if !freshUntil.IsZero() {
		r.FreshUntil = freshUntil.UnixMilli()
	}
	body, err = json.Marshal(r)
	return body, payload, err
}

// isNil reports whether value is recorded as nil.
func isNil(value any) bool {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer, reflect.Map, reflect.Slice:
		return v.IsNil()
	}
	return false
}

// storedValue returns the value the local tier keeps. An ordinary value is
// decoded from the JSON written to Redis, so a local hit and a Redis hit return
// the same content.
func storedValue[T any](value T, payload []byte) (*T, error) {
	if isNil(value) {
		return new(T), nil
	}
	if reflect.TypeFor[T]().Implements(protoMessage) {
		return new(clone(&value)), nil
	}
	decoded, err := decodeValue[T](payload)
	if err != nil {
		return nil, fmt.Errorf("cache: value does not survive JSON: %w", err)
	}
	return decoded, nil
}

func decodeEntry[T any](body []byte, pttl int64, start time.Time) (*entry, error) {
	var raw record
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidRecord, err)
	}
	if raw.Value == nil || (raw.Nil && string(raw.Value) != "null") {
		return nil, errInvalidRecord
	}
	value := new(T)
	if !raw.Nil {
		var err error
		if value, err = decodeValue[T](raw.Value); err != nil {
			return nil, err
		}
	}
	e := &entry{value: value, size: len(body)}
	// PTTL comes from the script that read the value, so it is -1 when the key
	// has no expiry and otherwise the time left.
	if pttl >= 0 {
		e.serveUntil = start.Add(time.Duration(pttl) * time.Millisecond)
		// fresh_until is the writer's clock, so it may pass the retention.
		e.freshUntil = e.serveUntil
		if t := time.UnixMilli(raw.FreshUntil); raw.FreshUntil != 0 && t.Before(e.serveUntil) {
			e.freshUntil = t
		}
		return e, nil
	}
	if raw.FreshUntil != 0 {
		return nil, errors.New("cache: expiring entry has no Redis expiry")
	}
	e.freshUntil = start.Add(localRecheckInterval)
	e.serveUntil = e.freshUntil
	return e, nil
}

// decodeValue decodes the encoded value of a record as T.
func decodeValue[T any](data []byte) (*T, error) {
	value := new(T)
	if t := reflect.TypeFor[T](); t.Kind() == reflect.Pointer && t.Implements(protoMessage) {
		message := reflect.New(t.Elem()).Interface()
		if err := protojson.Unmarshal(data, message.(proto.Message)); err != nil {
			return nil, err
		}
		*value = message.(T)
		return value, nil
	}
	if err := json.Unmarshal(data, value); err != nil {
		return nil, err
	}
	return value, nil
}

var errInvalidRecord = errors.New("cache: invalid record")
