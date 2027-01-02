package cache

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	redisTimeout = 100 * time.Millisecond
	markerTTL    = time.Hour
)

// Scripts run by hash; go-redis sends the source when Redis does not have it.
var (
	// claimScript returns {marker, value, PTTL}. It claims a shared marker if the
	// value is absent or ARGV[3] asks for it, atomically with reading the value.
	// Deleting even an absent data key also removes the marker, fencing old fills.
	claimScript = redis.NewScript(`
local value = redis.call('GET', KEYS[1])
local marker = false
if not value or ARGV[3] == '1' then
    redis.call('SET', KEYS[2], ARGV[1], 'NX', 'EX', ARGV[2])
    marker = redis.call('GET', KEYS[2])
end
return {marker, value, redis.call('PTTL', KEYS[1])}
`)

	// Only the first still-fresh result may consume the marker and fill Redis.
	fillScript = redis.NewScript(`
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
`)
)

func markerKey(key string) string {
	return "cache.fill." + base64.RawURLEncoding.EncodeToString([]byte(key))
}

// claim reads the value of redisKey. It also returns the marker that permits a
// fill if there is no value or force is set.
func (c *Cache) claim[T any](ctx context.Context, redisKey string, force bool) (string, *entry, error) {
	start := time.Now()
	vals, err := claimScript.Run(ctx, c.rdb, []string{redisKey, markerKey(redisKey)}, rand.Text(), int(markerTTL/time.Second), force).Slice()
	if err != nil {
		return "", nil, err
	}
	marker, _ := vals[0].(string)
	if vals[1] == nil {
		return marker, nil, nil
	}
	e, err := decodeEntry[T]([]byte(vals[1].(string)), vals[2].(int64), start)
	return marker, e, err
}

func (c *Cache) storeRedis(redisKey, marker string, body []byte, freshUntil, deadline time.Time) (bool, error) {
	if !time.Now().Before(freshUntil) {
		return false, nil
	}
	millis := int64(0) // no expiry
	if !deadline.IsZero() {
		millis = deadline.UnixMilli()
	}
	ctx, cancel := context.WithTimeout(c.ctx, redisTimeout)
	defer cancel()
	v, err := fillScript.Run(ctx, c.rdb, []string{redisKey, markerKey(redisKey)}, marker, body, millis, freshUntil.UnixMilli()).Int64()
	if err != nil {
		return false, err
	}
	return v == 1, nil
}
