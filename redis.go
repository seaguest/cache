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

func (c *client) readRedis(ctx context.Context, key string, target reflect.Type) (*entry, error) {
	start := time.Now()
	vals, err := c.rdb.Eval(ctx, redisReadScript, []string{key}).Slice()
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
	e, decodeErr := decodeRedisEntry(vals[0], vals[1], start, target)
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

func (c *client) claim(ctx context.Context, key string, target reflect.Type) (string, *entry, error) {
	marker, err := newFillMarker()
	if err != nil {
		return "", nil, err
	}
	start := time.Now()
	vals, err := c.rdb.Eval(ctx, redisClaimScript, []string{key, markerKey(key)}, marker, markerTTL).Slice()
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
	e, err := decodeRedisEntry(vals[1], vals[2], start, target)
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
	ctx, cancel := context.WithTimeout(c.workCtx, redisTimeout)
	defer cancel()
	v, err := c.rdb.Eval(ctx, redisFillScript, []string{key, markerKey(key)}, marker, body, millis, freshUntil.UnixMilli()).Int64()
	if err != nil {
		return false, err
	}
	if v == 1 {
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
	callerCtx := ctx
	var cancelClose context.CancelFunc
	if deadline, ok := callerCtx.Deadline(); ok {
		ctx, cancelClose = context.WithDeadline(c.workCtx, deadline)
	} else {
		ctx, cancelClose = context.WithCancel(c.workCtx)
	}
	ctx = callerValueContext{Context: ctx, caller: callerCtx}
	stop := context.AfterFunc(callerCtx, cancelClose)
	defer func() { stop(); cancelClose() }()
	timed, cancel := context.WithTimeout(ctx, redisTimeout)
	err = c.rdb.Del(timed, name, markerKey(name)).Err()
	cancel()
	c.metric.finish(name, MetricTypeDeleteRedis, &err, delMetric)
	if err != nil {
		return err
	}
	timed, cancel = context.WithTimeout(ctx, redisTimeout)
	err = c.rdb.Publish(timed, c.deleteChannel(), name).Err()
	cancel()
	if err != nil && c.options.onError != nil {
		c.options.onError(callerCtx, err)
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

func decodeRedisEntry(raw, rawTTL any, start time.Time, target reflect.Type) (*entry, error) {
	body, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("cache: invalid Redis value %T", raw)
	}
	ttl, ok := rawTTL.(int64)
	if !ok {
		return nil, fmt.Errorf("cache: invalid Redis TTL %T", rawTTL)
	}
	return decodeEntry([]byte(body), ttl, start, target)
}

// callerValueContext retains request metadata while cache closure owns cancellation.
type callerValueContext struct {
	context.Context
	caller context.Context
}

func (c callerValueContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.caller.Value(key)
}
