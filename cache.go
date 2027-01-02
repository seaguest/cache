package cache

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrInvalidTTL indicates a negative, fractional-second, or overflowing TTL.
var ErrInvalidTTL = errors.New("cache: invalid ttl, must be non-negative whole seconds")

// Source is where a returned value came from.
type Source int

// The sources of a returned value.
const (
	SourceLocal Source = iota
	SourceRedis
	SourceLoader
)

func (s Source) String() string { return [...]string{"local", "redis", "loader"}[s] }

// Cache is a read-through cache with a local tier and shared invalidation.
type Cache struct {
	options options
	rdb     *redis.Client
	local   *local
	pubsub  *redis.PubSub
	mu      sync.Mutex
	flights map[string]*flight // by Redis key
}

// New constructs a cache whose local tier holds about localMaxBytes. The caller
// configures, owns and closes rdb, and calls Close to end the subscription to
// invalidations.
func New(rdb *redis.Client, localMaxBytes int64, opts ...Option) *Cache {
	c := newCache(rdb, localMaxBytes, opts...)
	c.pubsub = rdb.Subscribe(context.Background(), c.channel())
	go c.watch(c.pubsub.ChannelWithSubscriptions())
	return c
}

func newCache(rdb *redis.Client, localMaxBytes int64, opts ...Option) *Cache {
	o := options{loadTimeout: 10 * time.Second}
	for _, opt := range opts {
		opt(&o)
	}
	o.namespace = cmp.Or(o.namespace, "default")
	o.redisTTLFactor = cmp.Or(o.redisTTLFactor, 4)
	if o.redisTTLFactor < 1 {
		panic("cache: RedisTTLFactor must be positive")
	}
	if o.loadTimeout <= 0 {
		panic("cache: LoadTimeout must be positive")
	}
	if rdb == nil {
		panic("cache: Redis client is nil")
	}
	return &Cache{options: o, rdb: rdb, local: newLocal(localMaxBytes), flights: map[string]*flight{}}
}

// watch applies the invalidations of all processes until Close. go-redis
// reconnects and subscribes again; anything may have been missed until then.
func (c *Cache) watch(messages <-chan any) {
	for message := range messages {
		switch m := message.(type) {
		case *redis.Subscription:
			c.local.clear()
		case *redis.Message:
			c.local.delete(m.Payload)
		}
	}
}

// Close ends the subscription to invalidations.
func (c *Cache) Close() error { return c.pubsub.Close() }

func (c *Cache) redisKey(key string) string { return c.options.namespace + ":" + key }
func (c *Cache) channel() string            { return c.options.namespace + ":delete_channel" }

// Get returns the value of key, calling load on a miss. The caller owns the
// result. A Protobuf message is supported as a pointer T, not as a struct value.
// Get does not wait for the write of a loaded value to Redis.
func (c *Cache) Get[T any](ctx context.Context, key string, ttl time.Duration, load func(context.Context) (T, error), opts ...GetOption) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if ttl < 0 || ttl%time.Second != 0 || (ttl > 0 && int64(ttl) > math.MaxInt64/int64(c.options.redisTTLFactor)) {
		return zero, ErrInvalidTTL
	}
	if c.options.disabled {
		value, err := load(ctx)
		if err == nil {
			c.observe(key, SourceLoader, false)
		}
		return value, err
	}
	read := getOptions{allowStale: true}
	for _, opt := range opts {
		opt(&read)
	}
	redisKey := c.redisKey(key)
	var (
		record []byte
		stale  bool
		err    error
	)
	source := SourceLocal
	if read.allowStale {
		record = c.local.get(redisKey)
	}
	if record != nil {
		stale, err = isStale(record)
	} else {
		source = SourceRedis
		record, stale, err = c.read(ctx, redisKey)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return zero, ctxErr
	}
	if err == nil && record != nil && (!stale || read.allowStale) {
		var value T
		if value, err = decode[T](record); err == nil {
			if stale {
				// Refresh without waiting.
				c.join(ctx, redisKey, ttl, load, true, source == SourceLocal)
			} else if source == SourceRedis {
				c.keep(redisKey, record, ttl)
			}
			c.observe(key, source, stale)
			return value, nil
		}
		if source == SourceLocal {
			c.local.delete(redisKey)
		}
	}
	// A record that does not decode is a miss.
	if err != nil {
		c.report("read", err)
	}
	// AllowStale(false) does not take the record from the local tier.
	f := c.join(ctx, redisKey, ttl, load, read.allowStale, false)
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-f.done:
	}
	if f.err != nil {
		return zero, f.err
	}
	value, err := decode[T](f.record)
	if err != nil {
		return zero, fmt.Errorf("cache: decode: %w", err)
	}
	c.observe(key, f.source, false)
	return value, nil
}

// read gets the record of redisKey from Redis. A nil record is a miss.
func (c *Cache) read(ctx context.Context, redisKey string) (record []byte, stale bool, err error) {
	record, err = c.rdb.Get(ctx, redisKey).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err == nil {
		stale, err = isStale(record)
	}
	if err != nil {
		return nil, false, err
	}
	return record, stale, nil
}

// keep puts record in the local tier for as long as it may be served, fresh or
// stale, and at most for localLifetime.
func (c *Cache) keep(redisKey string, record []byte, ttl time.Duration) {
	expires := time.Now().Add(localLifetime)
	if freshUntil := int64(binary.BigEndian.Uint64(record)); freshUntil != 0 {
		end := time.UnixMilli(freshUntil).Add(ttl * time.Duration(c.options.redisTTLFactor-1))
		if end.Before(expires) {
			expires = end
		}
	}
	c.local.set(redisKey, record, expires)
}

// Delete removes key from Redis and from the local tier of every process.
func (c *Cache) Delete(ctx context.Context, key string) error {
	redisKey := c.redisKey(key)
	_, err := c.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, redisKey)
		p.Publish(ctx, c.channel(), redisKey)
		return nil
	})
	// A later Get must not join a flight that may hold the deleted value.
	c.mu.Lock()
	delete(c.flights, redisKey)
	c.mu.Unlock()
	c.local.delete(redisKey)
	return err
}

// LocalStats returns the local entries.
func (c *Cache) LocalStats() []LocalEntry { return c.local.entries(c.redisKey("")) }

func (c *Cache) observe(key string, source Source, stale bool) {
	if c.options.onRead != nil {
		c.options.onRead(key, source, stale)
	}
}

func (c *Cache) report(operation string, err error) {
	if c.options.onError != nil {
		c.options.onError(fmt.Errorf("cache: %s: %w", operation, err))
		return
	}
	slog.Warn("cache operation failed", "operation", operation, "error", err)
}
