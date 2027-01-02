package cache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// flight is the one read and load of a key that its concurrent callers share.
// staleRecord is set before staleReady closes; record, source and err before
// done closes.
type flight struct {
	staleReady, done    chan struct{}
	staleRecord, record []byte
	source              Source
	err                 error
}

// join returns the flight of redisKey, starting it if there is none. The flight
// is detached from the cancellation of the caller that started it. With skipRead
// it loads without reading Redis first.
func (c *Cache) join[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), skipRead bool) *flight {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.flights[redisKey]
	if f == nil {
		f = &flight{staleReady: make(chan struct{}), done: make(chan struct{})}
		c.flights[redisKey] = f
		go c.run(context.WithoutCancel(ctx), redisKey, ttl, load, skipRead, f)
	}
	return f
}

// wait returns a fresh record or, if allowed, a stale one as soon as there is
// one, also when the load then fails.
func (f *flight) wait(ctx context.Context, allowStale bool) (record []byte, source Source, stale bool, err error) {
	var staleReady <-chan struct{}
	if allowStale {
		staleReady = f.staleReady
	}
	select {
	case <-ctx.Done():
		return nil, 0, false, ctx.Err()
	case <-staleReady:
	case <-f.done:
	}
	if isClosed(f.done) && f.err == nil {
		return f.record, f.source, false, nil
	}
	if allowStale && isClosed(f.staleReady) {
		return f.staleRecord, SourceRedis, true, nil
	}
	return nil, 0, false, f.err
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// run hands the record to the waiters, and keeps it locally, before it writes
// it. The flight stays joinable until the write has ended, so a key is not
// loaded again meanwhile.
func (c *Cache) run[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), skipRead bool, f *flight) {
	// finish leaves the map before it wakes the waiters, so that their next
	// call starts anew.
	finish := func() {
		c.forget(redisKey, f)
		close(f.done)
	}
	if !skipRead {
		record, err := c.rdb.Get(ctx, redisKey).Bytes()
		var stale bool
		if err == nil {
			stale, err = isStale(record)
		}
		switch {
		case errors.Is(err, redis.Nil):
		case err != nil:
			c.report("read", err)
		case stale:
			f.staleRecord = record
			close(f.staleReady)
		default:
			c.local.set(redisKey, record)
			f.record, f.source = record, SourceRedis
			finish()
			return
		}
	}
	record, err := c.load(ctx, ttl, load)
	if err != nil {
		c.report("load", err)
		f.err = err
		finish()
		return
	}
	c.local.set(redisKey, record)
	f.record, f.source = record, SourceLoader
	close(f.done)
	// Zero, for TTL 0, sets no expiry.
	if err := c.rdb.Set(ctx, redisKey, record, ttl*time.Duration(c.options.redisTTLFactor)).Err(); err != nil {
		c.report("write", err)
	}
	c.forget(redisKey, f)
}

// forget removes f, unless Delete already made room for another flight.
func (c *Cache) forget(redisKey string, f *flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flights[redisKey] == f {
		delete(c.flights, redisKey)
	}
}

// load calls the loader and encodes its value.
func (c *Cache) load[T any](ctx context.Context, ttl time.Duration, load func(context.Context) (T, error)) (record []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cache: load panic: %v", r)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, c.options.loadTimeout)
	defer cancel()
	value, err := load(ctx)
	if err != nil {
		return nil, err
	}
	return encode(value, ttl)
}
