package cache

import (
	"context"
	"fmt"
	"time"
)

// flight is the one load of a key that its concurrent callers share. record,
// source and err are set before done closes.
type flight struct {
	done   chan struct{}
	record []byte
	source Source
	err    error
}

// join returns the flight of redisKey, starting it if there is none. The flight
// is detached from the cancellation of the caller that started it.
//
// A caller may have read just before an earlier flight ended. With recheck, a
// fresh record that such a flight left locally is returned instead of loading
// again. With reread, the flight reads Redis before it loads.
func (c *Cache) join[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), recheck, reread bool) *flight {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.flights[redisKey]; f != nil {
		return f
	}
	f := &flight{done: make(chan struct{})}
	if recheck {
		if record := c.local.get(redisKey); record != nil {
			if stale, err := isStale(record); err == nil && !stale {
				f.record, f.source = record, SourceLocal
				close(f.done)
				return f
			}
		}
	}
	c.flights[redisKey] = f
	go c.run(context.WithoutCancel(ctx), redisKey, ttl, load, reread, f)
	return f
}

// run hands the record to the waiters, and keeps it locally, before it writes
// it. The flight stays joinable until the write has ended, so a key is not
// loaded again meanwhile.
func (c *Cache) run[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), reread bool, f *flight) {
	// finish leaves the map before it wakes the waiters, so that their next
	// call starts anew.
	finish := func() {
		c.forget(redisKey, f)
		close(f.done)
	}
	// Another process may have refreshed a record that was stale locally.
	if reread {
		record, stale, err := c.read(ctx, redisKey)
		if err != nil {
			c.report("read", err)
		} else if record != nil && !stale {
			c.keep(redisKey, record, ttl)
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
	c.keep(redisKey, record, ttl)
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
