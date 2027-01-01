package cache

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/gomodule/redigo/redis"
)

const redisTimeout = 100 * time.Millisecond
const markerTTL = 3600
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

func newFillMarker() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (c *client) redisDo(ctx context.Context, command string, args ...any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-c.done:
		return nil, errClosed
	default:
	}
	conn := c.options.getConn()
	if conn == nil {
		return nil, errors.New("cache: nil Redis connection")
	}
	defer conn.Close()
	select {
	case <-c.done:
		return nil, errClosed
	default:
	}
	timed, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	return redis.DoContext(conn, timed, command, args...)
}

func (c *client) report(operation string, err error) {
	if err == nil || errors.Is(err, errClosed) {
		return
	}
	if c.options.onError != nil {
		c.options.onError(context.Background(), fmt.Errorf("cache: %s: %w", operation, err))
		return
	}
	slog.Warn("cache operation failed", "operation", operation)
}

func (c *client) readRedis(key string, target reflect.Type) (*entry, error) {
	start := time.Now()
	reply, err := c.redisDo(context.Background(), "EVAL", redisReadScript, 1, key)
	if err != nil {
		return nil, err
	}
	vals, err := redis.Values(reply, nil)
	if err != nil {
		return nil, err
	}
	if len(vals) != 2 {
		return nil, errors.New("cache: invalid Redis read response")
	}
	if vals[0] == nil {
		c.metric.finish(key, MetricTypeGetRedisMiss, nil, start)
		return nil, nil
	}
	body, err := redis.Bytes(vals[0], nil)
	if err != nil {
		return nil, err
	}
	ttl, err := redis.Int64(vals[1], nil)
	if err != nil {
		return nil, err
	}
	e, decodeErr := decodeEntry(body, ttl, start, target)
	if decodeErr != nil {
		return nil, decodeErr
	}
	if c.metric.onMetric != nil {
		now := time.Now()
		kind := MetricTypeGetRedisExpired
		if e.fresh(now) {
			kind = MetricTypeGetRedisHit
		}
		c.metric.record(key, kind, now.Sub(start))
	}
	return e, nil
}

func (c *client) claim(key string, target reflect.Type) (string, *entry, error) {
	marker, err := newFillMarker()
	if err != nil {
		return "", nil, err
	}
	start := time.Now()
	reply, err := c.redisDo(context.Background(), "EVAL", redisClaimScript, 2, key, markerKey(key), marker, markerTTL)
	if err != nil {
		return "", nil, err
	}
	vals, err := redis.Values(reply, nil)
	if err != nil {
		return "", nil, err
	}
	if len(vals) != 3 {
		return "", nil, errors.New("cache: invalid Redis claim response")
	}
	marker, err = redis.String(vals[0], nil)
	if err != nil {
		return "", nil, err
	}
	if vals[1] == nil {
		return marker, nil, nil
	}
	body, err := redis.Bytes(vals[1], nil)
	if err != nil {
		return "", nil, err
	}
	ttl, err := redis.Int64(vals[2], nil)
	if err != nil {
		return "", nil, err
	}
	e, err := decodeEntry(body, ttl, start, target)
	if err != nil {
		return marker, nil, err
	}
	return marker, e, nil
}

func (c *client) fillRedis(key, marker string, body []byte, freshUntil, deadline time.Time) (accepted bool, err error) {
	started := c.metric.start()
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
	reply, err := c.redisDo(context.Background(), "EVAL", redisFillScript, 2, key, markerKey(key), marker, body, millis, freshUntil.UnixMilli())
	if err != nil {
		return false, err
	}
	v, err := redis.Int(reply, nil)
	if err == nil && v == 1 {
		c.metric.finish(key, MetricTypeSetRedis, nil, started)
	}
	return v == 1, err
}

func (c *client) Delete(ctx context.Context, key string) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return errClosed
	}
	name := c.namespacedKey(key)
	defer c.metric.finish(name, MetricTypeDeleteCache, &err, c.metric.start())
	c.invalidate(name)
	defer c.invalidate(name)
	delMetric := c.metric.start()
	_, err = c.redisDo(ctx, "DEL", name, markerKey(name))
	c.metric.finish(name, MetricTypeDeleteRedis, &err, delMetric)
	if err != nil {
		return err
	}
	_, err = c.redisDo(ctx, "PUBLISH", c.deleteChannel(), name)
	if err != nil && c.options.onError != nil {
		c.options.onError(ctx, err)
	}
	return err
}

func (c *client) invalidate(name string) {
	started := c.metric.start()
	c.mu.Lock()
	c.mem.delete(name)
	delete(c.loads, name)
	c.mu.Unlock()
	c.metric.finish(name, MetricTypeDeleteMem, nil, started)
}
