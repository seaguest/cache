package cache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/seaguest/deepcopy"
	"google.golang.org/protobuf/proto"
)

var (
	// ErrInvalidTTL indicates a negative, fractional-second, or overflowing TTL.
	ErrInvalidTTL = errors.New("cache: invalid ttl, must be non-negative whole seconds")
	// ErrClosed indicates a Get or Delete on a closed Cache, or a Get interrupted
	// by Close.
	ErrClosed = errors.New("cache: closed")
)

// Source is where a returned value came from.
type Source int

// The sources of a returned value.
const (
	SourceLocal Source = iota
	SourceRedis
	SourceLoader
)

func (s Source) String() string { return [...]string{"local", "redis", "loader"}[s] }

// Cache is a read-through cache with shared invalidation.
type Cache struct {
	options options
	rdb     *redis.Client
	ctx     context.Context // canceled by Close
	cancel  context.CancelFunc
	local   *lru
	mu      sync.Mutex
	flights map[string]*flight
}

// New constructs a cache whose local tier holds about localMaxBytes. The caller
// owns and closes rdb.
func New(rdb *redis.Client, localMaxBytes int64, opts ...Option) *Cache {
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
	timeout := redisTimeout
	for _, configured := range []time.Duration{rdb.Options().ReadTimeout, rdb.Options().WriteTimeout} {
		if configured > 0 && configured < timeout {
			timeout = configured
		}
	}
	if !rdb.Options().ContextTimeoutEnabled {
		rdb = rdb.WithTimeout(timeout)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Cache{options: o, rdb: rdb, ctx: ctx, cancel: cancel, local: newLRU(localMaxBytes), flights: make(map[string]*flight)}
	if !o.disabled {
		go c.watchInvalidations()
	}
	return c
}

// Close stops cache-owned work. It does not close the Redis client.
func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancel()
	clear(c.flights)
	c.local.clear()
	return nil
}

func (c *Cache) redisKey(key string) string { return c.options.namespace + ":" + key }
func (c *Cache) deleteChannel() string      { return c.options.namespace + ":delete_channel" }

// Get returns the value of key, calling load on a miss. The caller owns the
// result. A Protobuf message is supported as a pointer T, not as a struct value.
func (c *Cache) Get[T any](ctx context.Context, key string, ttl time.Duration, load func(context.Context) (T, error), opts ...GetOption) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if load == nil {
		return zero, errors.New("cache: nil loader")
	}
	if ttl < 0 || ttl%time.Second != 0 || (ttl > 0 && int64(ttl) > math.MaxInt64/int64(c.options.redisTTLFactor)) {
		return zero, ErrInvalidTTL
	}
	if c.ctx.Err() != nil {
		return zero, ErrClosed
	}
	redisKey, now := c.redisKey(key), time.Now()
	if e := c.lookup[T](redisKey, now); e != nil && e.fresh(now) {
		return c.deliver[T](key, e, SourceLocal, false), nil
	}
	read := getOptions{allowStale: true}
	for _, opt := range opts {
		opt(&read)
	}
	f := c.startFlight(ctx, redisKey, ttl, load, read.allowStale)
	got, err := c.wait(ctx, f, read.allowStale)
	if err != nil {
		return zero, err
	}
	return c.deliver[T](key, got.e, got.source, got.stale), nil
}

// lookup returns the usable local entry of key that holds a T.
func (c *Cache) lookup[T any](redisKey string, now time.Time) *entry {
	e := c.local.get(redisKey)
	if e == nil || !e.usable(now) {
		return nil
	}
	if _, ok := e.value.(*T); !ok {
		return nil
	}
	return e
}

// deliver copies the value of e for one caller and reports the read.
func (c *Cache) deliver[T any](key string, e *entry, source Source, stale bool) T {
	value := clone(e.value.(*T))
	if c.options.onRead != nil {
		c.options.onRead(key, source, stale)
	}
	return value
}

// clone copies a stored value. Private references that deepcopy keeps are shared.
func clone[T any](stored *T) (value T) {
	if message, ok := any(*stored).(proto.Message); ok {
		return proto.Clone(message).(T)
	}
	if copied := deepcopy.Copy(stored).(*T); copied != nil {
		value = *copied
	}
	return value
}

// Delete invalidates key across cache instances.
func (c *Cache) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.ctx.Err() != nil {
		return ErrClosed
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()
	redisKey := c.redisKey(key)
	c.invalidate(redisKey)
	defer c.invalidate(redisKey)

	timed, done := context.WithTimeout(ctx, redisTimeout)
	defer done()
	if err := c.rdb.Del(timed, redisKey, markerKey(redisKey)).Err(); err != nil {
		return err
	}
	timed, done = context.WithTimeout(ctx, redisTimeout)
	defer done()
	return c.rdb.Publish(timed, c.deleteChannel(), redisKey).Err()
}

func (c *Cache) invalidate(redisKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.local.delete(redisKey)
	delete(c.flights, redisKey)
}

// LocalStats returns the usable local entries and the eviction count.
func (c *Cache) LocalStats() LocalStats { return c.local.stats(c.redisKey("")) }

// report drops every failure once Close was called, including one that happened
// just before it and was not reported yet. Close cancels cache-owned work, and
// the resulting errors are not failures.
func (c *Cache) report(operation string, err error) {
	if err == nil || c.ctx.Err() != nil {
		return
	}
	if c.options.onError != nil {
		c.options.onError(fmt.Errorf("cache: %s: %w", operation, err))
		return
	}
	slog.Warn("cache operation failed", "operation", operation, "error", err)
}
