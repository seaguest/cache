package cache

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"google.golang.org/protobuf/proto"
)

// A record is the time it stops being fresh, as 8 bytes of big-endian Unix
// milliseconds (0 = never), followed by the value: JSON, or Protobuf when T is a
// pointer message.
const headerSize = 8

// nilMessage is the payload of a nil Protobuf message. No message encodes to it,
// because field number 0 is invalid; an empty message encodes to nothing.
const nilMessage = "\x00"

var protoMessage = reflect.TypeFor[proto.Message]()

func isMessage(t reflect.Type) bool { return t.Kind() == reflect.Pointer && t.Implements(protoMessage) }

func encode[T any](value T, ttl time.Duration) ([]byte, error) {
	var freshUntil int64
	if ttl > 0 {
		freshUntil = time.Now().Add(ttl).UnixMilli()
	}
	record := binary.BigEndian.AppendUint64(nil, uint64(freshUntil))
	if isMessage(reflect.TypeFor[T]()) {
		message := any(value).(proto.Message)
		if !message.ProtoReflect().IsValid() {
			return append(record, nilMessage...), nil
		}
		return proto.MarshalOptions{}.MarshalAppend(record, message)
	}
	// Through the pointer, a MarshalJSON with a pointer receiver is used.
	payload, err := json.Marshal(&value)
	return append(record, payload...), err
}

func isStale(record []byte) (bool, error) {
	if len(record) < headerSize {
		return false, errors.New("invalid record")
	}
	freshUntil := int64(binary.BigEndian.Uint64(record))
	return freshUntil != 0 && time.Now().UnixMilli() >= freshUntil, nil
}

// decode returns a new value on each call, so every caller owns its result.
func decode[T any](record []byte) (value T, err error) {
	payload := record[headerSize:]
	if t := reflect.TypeFor[T](); isMessage(t) {
		if string(payload) == nilMessage {
			return value, nil
		}
		value = reflect.New(t.Elem()).Interface().(T)
		err = proto.Unmarshal(payload, any(value).(proto.Message))
		return value, err
	}
	err = json.Unmarshal(payload, &value)
	return value, err
}
