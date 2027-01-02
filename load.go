package cache

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"
)

// flight is the shared load of one key and type. stale and staleSource are set
// before staleReady closes; result, source and err before ready closes.
type flight struct {
	valueType           reflect.Type
	staleReady          chan struct{}
	ready               chan struct{}
	done                chan struct{} // closed after the fill
	stale, result       *entry
	staleSource, source Source
	err                 error
}

func newFlight(valueType reflect.Type) *flight {
	return &flight{valueType: valueType, staleReady: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{})}
}

func (f *flight) offerStale(e *entry, source Source) {
	if f.stale == nil {
		f.stale, f.staleSource = e, source
		close(f.staleReady)
	}
}

func (f *flight) finish(result *entry, source Source, err error) {
	f.result, f.source, f.err = result, source, err
	close(f.ready)
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// startFlight joins the reusable flight of redisKey or starts one.
func (c *Cache) startFlight[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), allowStale bool) *flight {
	c.mu.Lock()
	defer c.mu.Unlock()
	now, valueType := time.Now(), reflect.TypeFor[T]()
	if existing := c.flights[redisKey]; existing != nil && existing.valueType == valueType {
		// A completed flight that is no longer reusable may still be filling.
		// Replace it without disturbing its waiters.
		if !isClosed(existing.ready) || existing.err == nil && existing.result.usable(now) && (allowStale || existing.result.fresh(now)) {
			return existing
		}
	}
	f := newFlight(valueType)
	if c.ctx.Err() != nil {
		f.finish(nil, SourceLocal, ErrClosed)
		close(f.done)
		return f
	}
	if e := c.lookup[T](redisKey, now); e != nil {
		if e.fresh(now) {
			f.finish(e, SourceLocal, nil)
			close(f.done)
			return f
		}
		f.offerStale(e, SourceLocal)
	}
	if !c.options.disabled {
		c.flights[redisKey] = f
	}
	// Loaders keep the caller's values but not its cancellation.
	go c.run(context.WithoutCancel(ctx), redisKey, ttl, load, f)
	return f
}

// wait blocks until the caller can take a value: a completed result first, then
// a usable stale value if allowed, also over an error.
func (c *Cache) wait(ctx context.Context, f *flight, allowStale bool) (*entry, Source, bool, error) {
	var staleReady <-chan struct{}
	if allowStale {
		staleReady = f.staleReady
	}
	for {
		select {
		case <-staleReady:
			staleReady = nil
		case <-f.ready:
		case <-ctx.Done():
			return nil, SourceLocal, false, ctx.Err()
		case <-c.ctx.Done():
			return nil, SourceLocal, false, ErrClosed
		}
		ready := isClosed(f.ready)
		if ready && f.err == nil {
			return f.result, f.source, !f.result.fresh(time.Now()), nil
		}
		if allowStale && isClosed(f.staleReady) && f.stale.usable(time.Now()) {
			return f.stale, f.staleSource, true, nil
		}
		if ready {
			return nil, SourceLocal, false, f.err
		}
	}
}

func (c *Cache) run[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), f *flight) {
	defer func() {
		// User loaders, MarshalJSON and UnmarshalJSON run on this goroutine.
		if r := recover(); r != nil {
			c.fail(f, fmt.Errorf("cache: load panic: %v", r))
		}
		c.mu.Lock()
		if c.flights[redisKey] == f {
			delete(c.flights, redisKey)
		}
		c.mu.Unlock()
		close(f.done)
	}()
	var cached *entry
	var marker string
	if !c.options.disabled {
		cached, marker = c.readOrClaim[T](redisKey, f)
	}
	if c.ctx.Err() != nil {
		f.finish(nil, SourceLocal, ErrClosed)
		return
	}
	if cached != nil {
		c.storeLocal(redisKey, f, cached)
		f.finish(cached, SourceRedis, nil)
		return
	}
	value, body, err := c.loadEntry(ctx, ttl, load)
	if err != nil {
		c.fail(f, err)
		return
	}
	f.finish(value, SourceLoader, nil)
	if c.ctx.Err() == nil {
		c.store(redisKey, f, value, body, ttl, marker)
	}
}

// fail ends the flight with err. It reports err when callers may not see it.
func (c *Cache) fail(f *flight, err error) {
	finished := isClosed(f.ready)
	if finished || f.stale != nil {
		c.report("load", err)
	}
	if !finished {
		f.finish(nil, SourceLocal, err)
	}
}

// readOrClaim returns a fresh Redis value, or the marker that permits a fill.
func (c *Cache) readOrClaim[T any](redisKey string, f *flight) (*entry, string) {
	ctx, cancel := context.WithTimeout(c.ctx, redisTimeout)
	defer cancel()
	value, err := c.readRedis[T](ctx, redisKey)
	if err != nil {
		c.report("read Redis", err)
		if !errors.Is(err, errInvalidRecord) {
			return nil, ""
		}
	} else if value != nil {
		if now := time.Now(); value.usable(now) {
			if value.fresh(now) {
				return value, ""
			}
			f.offerStale(value, SourceRedis)
		}
	}
	if c.ctx.Err() != nil {
		return nil, ""
	}
	marker, value, err := c.claim[T](ctx, redisKey)
	if err != nil && !errors.Is(err, errInvalidRecord) {
		c.report("claim Redis fill", err)
		return nil, ""
	}
	if value != nil {
		if now := time.Now(); value.usable(now) && value.fresh(now) {
			return value, ""
		}
	}
	return nil, marker
}

// loadEntry calls the loader and returns the local entry and the Redis record.
func (c *Cache) loadEntry[T any](ctx context.Context, ttl time.Duration, load func(context.Context) (T, error)) (*entry, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.options.loadTimeout)
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()
	value, err := load(ctx)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	var freshUntil time.Time
	if ttl > 0 {
		freshUntil = now.Add(ttl)
	}
	body, payload, err := encodeRecord(value, freshUntil)
	if err != nil {
		return nil, nil, err
	}
	snapshot, err := storedValue(value, payload)
	if err != nil {
		return nil, nil, err
	}
	result := &entry{value: snapshot, size: len(body)}
	if ttl > 0 {
		result.freshUntil = time.UnixMilli(freshUntil.UnixMilli())
		result.serveUntil = now.Add(ttl * time.Duration(c.options.redisTTLFactor))
		if result.freshUntil.After(result.serveUntil) {
			result.freshUntil = result.serveUntil
		}
	} else {
		result.freshUntil = now.Add(localRecheckInterval)
		result.serveUntil = result.freshUntil
	}
	return result, body, nil
}

// store fills Redis and then the local tier. A rejected fill is stored in neither.
func (c *Cache) store(redisKey string, f *flight, value *entry, body []byte, ttl time.Duration, marker string) {
	if marker != "" {
		var deadline time.Time
		if ttl > 0 {
			deadline = value.serveUntil
		}
		accepted, err := c.storeRedis(redisKey, marker, body, value.freshUntil, deadline)
		if err != nil {
			c.report("write Redis", err)
		} else if !accepted || !value.usable(time.Now()) {
			return
		}
	}
	c.storeLocal(redisKey, f, value)
}

// storeLocal stores e unless the flight was detached by an invalidation or Close.
func (c *Cache) storeLocal(redisKey string, f *flight, e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flights[redisKey] == f {
		c.local.set(redisKey, e)
	}
}
