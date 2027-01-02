package cache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

// ErrInvalidTTL indicates a negative, fractional-second, or overflowing TTL.
var ErrInvalidTTL = errors.New("cache: invalid ttl, must be non-negative whole seconds")

// Source is where a returned value came from.
type Source int

// The sources of a returned value. SourceRedis includes a hit in the client-side
// cache of go-redis.
const (
	SourceRedis Source = iota
	SourceLoader
)

func (s Source) String() string { return [...]string{"redis", "loader"}[s] }

// Cache is a read-through cache in Redis.
type Cache struct {
	options options
	rdb     *redis.Client
	loads   singleflight.Group
}

// New constructs a cache. The caller configures, owns and closes rdb. Enable
// client-side caching on it to serve hits from process memory.
func New(rdb *redis.Client, opts ...Option) *Cache {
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
	return &Cache{options: o, rdb: rdb}
}

func (c *Cache) redisKey(key string) string { return c.options.namespace + ":" + key }

// loaded is what one shared load gives to each of its waiters.
type loaded struct {
	record []byte
	source Source
}

// Get returns the value of key, calling load on a miss. The caller owns the
// result. A Protobuf message is supported as a pointer T, not as a struct value.
func (c *Cache) Get[T any](ctx context.Context, key string, ttl time.Duration, load func(context.Context) (T, error), opts ...GetOption) (T, error) {
	var zero T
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
	redisKey, readCtx := c.redisKey(key), ctx
	if !read.allowStale {
		readCtx = redis.WithoutCache(ctx)
	}
	record, err := c.rdb.Get(readCtx, redisKey).Bytes()
	var stale bool
	if err == nil {
		if stale, err = isStale(record); err == nil && (!stale || read.allowStale) {
			var value T
			if value, err = decode[T](record); err == nil {
				if stale {
					c.loads.DoChan(redisKey, func() (any, error) { return c.load[T](ctx, redisKey, ttl, load, true) })
				}
				c.observe(key, SourceRedis, stale)
				return value, nil
			}
		}
	}
	if cause := ctx.Err(); cause != nil {
		return zero, cause
	}
	// After a failed read, another one would only fail or decode the same bytes.
	recheck := err == nil || errors.Is(err, redis.Nil)
	if !recheck {
		c.report("read", err)
	}
	ch := c.loads.DoChan(redisKey, func() (any, error) { return c.load[T](ctx, redisKey, ttl, load, recheck) })
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			return zero, r.Err
		}
		got := r.Val.(loaded)
		value, err := decode[T](got.record)
		if err != nil {
			return zero, fmt.Errorf("cache: decode: %w", err)
		}
		c.observe(key, got.source, false)
		return value, nil
	}
}

// load runs once for all concurrent callers of one key, detached from the
// cancellation of the caller that started it.
func (c *Cache) load[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), recheck bool) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cache: load panic: %v", r)
		}
		if err != nil {
			c.report("load", err)
		}
	}()
	ctx = context.WithoutCancel(ctx)
	// The client-side cache can lag behind the write of an earlier load until its
	// invalidation is applied, so ask Redis itself before loading again.
	if recheck {
		if record, err := c.rdb.Get(redis.WithoutCache(ctx), redisKey).Bytes(); err == nil {
			if stale, err := isStale(record); err == nil && !stale {
				return loaded{record, SourceRedis}, nil
			}
		}
	}
	loadCtx, cancel := context.WithTimeout(ctx, c.options.loadTimeout)
	defer cancel()
	value, err := load(loadCtx)
	if err != nil {
		return nil, err
	}
	record, err := encode(value, ttl)
	if err != nil {
		return nil, err
	}
	// Zero, for TTL 0, sets no expiry.
	if err := c.rdb.Set(ctx, redisKey, record, ttl*time.Duration(c.options.redisTTLFactor)).Err(); err != nil {
		c.report("write", err)
	}
	return loaded{record, SourceLoader}, nil
}

// Delete removes key. Redis then invalidates it in every client that tracks it,
// including this one.
func (c *Cache) Delete(ctx context.Context, key string) error {
	return c.rdb.Del(ctx, c.redisKey(key)).Err()
}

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
