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

func (f *flight) finish(e *entry, source Source, err error) {
	f.result, f.source, f.err = e, source, err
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

// served is what one waiter takes from a flight.
type served struct {
	e      *entry
	source Source
	stale  bool
}

// wait blocks until the caller can take a value: a completed result first, then
// a usable stale value if allowed, also over an error.
func (c *Cache) wait(ctx context.Context, f *flight, allowStale bool) (served, error) {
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
			return served{}, ctx.Err()
		case <-c.ctx.Done():
			return served{}, ErrClosed
		}
		ready := isClosed(f.ready)
		if ready && f.err == nil {
			return served{f.result, f.source, !f.result.fresh(time.Now())}, nil
		}
		if allowStale && isClosed(f.staleReady) && f.stale.usable(time.Now()) {
			return served{f.stale, f.staleSource, true}, nil
		}
		if ready {
			return served{}, f.err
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
	loaded, body, err := c.loadEntry(ctx, ttl, load)
	if err != nil {
		c.fail(f, err)
		return
	}
	f.finish(loaded, SourceLoader, nil)
	if c.ctx.Err() == nil {
		c.store(redisKey, f, loaded, body, ttl, marker)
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
// A missing value costs one round trip, which also claims the marker. A stale or
// corrupt value costs a second one, after it was offered to waiters.
func (c *Cache) readOrClaim[T any](redisKey string, f *flight) (*entry, string) {
	ctx, cancel := context.WithTimeout(c.ctx, redisTimeout)
	defer cancel()
	marker, e, err := c.claim[T](ctx, redisKey, false)
	switch {
	case err != nil:
		c.report("read Redis", err)
		if !errors.Is(err, errInvalidRecord) {
			return nil, ""
		}
	case e == nil:
		return nil, marker
	case e.usable(time.Now()):
		if e.fresh(time.Now()) {
			return e, ""
		}
		f.offerStale(e, SourceRedis)
	}
	if c.ctx.Err() != nil {
		return nil, ""
	}
	marker, e, err = c.claim[T](ctx, redisKey, true)
	if err != nil && !errors.Is(err, errInvalidRecord) {
		c.report("claim Redis fill", err)
		return nil, ""
	}
	if e != nil {
		if now := time.Now(); e.usable(now) && e.fresh(now) {
			return e, ""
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
	e := &entry{value: snapshot, size: len(body)}
	if ttl > 0 {
		e.freshUntil = time.UnixMilli(freshUntil.UnixMilli())
		e.serveUntil = now.Add(ttl * time.Duration(c.options.redisTTLFactor))
	} else {
		e.freshUntil = now.Add(localRecheckInterval)
		e.serveUntil = e.freshUntil
	}
	return e, body, nil
}

// store fills Redis and then the local tier. A rejected fill is stored in neither.
func (c *Cache) store(redisKey string, f *flight, e *entry, body []byte, ttl time.Duration, marker string) {
	if marker != "" {
		var deadline time.Time
		if ttl > 0 {
			deadline = e.serveUntil
		}
		accepted, err := c.storeRedis(redisKey, marker, body, e.freshUntil, deadline)
		if err != nil {
			c.report("write Redis", err)
		} else if !accepted || !e.usable(time.Now()) {
			return
		}
	}
	c.storeLocal(redisKey, f, e)
}

// storeLocal stores e unless the flight was detached by an invalidation or Close.
func (c *Cache) storeLocal(redisKey string, f *flight, e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flights[redisKey] == f {
		c.local.set(redisKey, e)
	}
}
