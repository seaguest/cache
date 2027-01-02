package cache

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"
)

const redisTimeout = 100 * time.Millisecond
const markerTTL = time.Hour
const redisReadScript = `
local value = redis.call('GET', KEYS[1])
return {value, redis.call('PTTL', KEYS[1])}
`

// Claim a shared marker and recheck the value atomically before loading.
// Deleting even an absent data key also removes this marker, fencing old fills.
const redisClaimScript = `
redis.call('SET', KEYS[2], ARGV[1], 'NX', 'EX', ARGV[2])
local marker = redis.call('GET', KEYS[2])
local value = redis.call('GET', KEYS[1])
return {marker, value, redis.call('PTTL', KEYS[1])}
`

// Only the first still-fresh result may consume the marker and fill Redis.
const redisFillScript = `
if redis.call('GET', KEYS[2]) ~= ARGV[1] then
    return 0
end
local now = redis.call('TIME')
local millis = now[1] * 1000 + math.floor(now[2] / 1000)
if millis >= tonumber(ARGV[4]) then
    return 0
end
redis.call('DEL', KEYS[2])
if tonumber(ARGV[3]) > 0 then
    redis.call('SET', KEYS[1], ARGV[2], 'PXAT', ARGV[3])
else
    redis.call('SET', KEYS[1], ARGV[2])
end
return 1
`

func markerKey(key string) string {
	return "cache.fill." + base64.RawURLEncoding.EncodeToString([]byte(key))
}

func (c *Cache) readRedis[T any](ctx context.Context, redisKey string) (*entry, error) {
	start := time.Now()
	vals, err := c.rdb.Eval(ctx, redisReadScript, []string{redisKey}).Slice()
	if err != nil {
		return nil, err
	}
	if len(vals) != 2 {
		return nil, errors.New("cache: invalid Redis read response")
	}
	if vals[0] == nil {
		return nil, nil
	}
	return decodeRedisEntry[T](vals[0], vals[1], start)
}

func (c *Cache) claim[T any](ctx context.Context, redisKey string) (string, *entry, error) {
	start := time.Now()
	vals, err := c.rdb.Eval(ctx, redisClaimScript, []string{redisKey, markerKey(redisKey)}, rand.Text(), int(markerTTL/time.Second)).Slice()
	if err != nil {
		return "", nil, err
	}
	if len(vals) != 3 {
		return "", nil, errors.New("cache: invalid Redis claim response")
	}
	marker, ok := vals[0].(string)
	if !ok {
		return "", nil, errors.New("cache: invalid Redis marker")
	}
	if vals[1] == nil {
		return marker, nil, nil
	}
	e, err := decodeRedisEntry[T](vals[1], vals[2], start)
	if err != nil {
		return marker, nil, err
	}
	return marker, e, nil
}

func (c *Cache) storeRedis(redisKey, marker string, body []byte, freshUntil, deadline time.Time) (bool, error) {
	if !time.Now().Before(freshUntil) {
		return false, nil
	}
	millis := int64(0)
	if !deadline.IsZero() {
		millis = deadline.UnixMilli()
		if !time.Now().Before(deadline) {
			return false, nil
		}
	}
	ctx, cancel := context.WithTimeout(c.workCtx, redisTimeout)
	defer cancel()
	v, err := c.rdb.Eval(ctx, redisFillScript, []string{redisKey, markerKey(redisKey)}, marker, body, millis, freshUntil.UnixMilli()).Int64()
	if err != nil {
		return false, err
	}
	return v == 1, nil
}

func decodeRedisEntry[T any](raw, rawTTL any, start time.Time) (*entry, error) {
	body, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("cache: invalid Redis value %T", raw)
	}
	ttl, ok := rawTTL.(int64)
	if !ok {
		return nil, fmt.Errorf("cache: invalid Redis TTL %T", rawTTL)
	}
	return decodeEntry[T]([]byte(body), ttl, start)
}
