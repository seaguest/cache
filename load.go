package cache

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"
)

// call is the shared work of one key and type. stale and staleSource are set
// before staleReady closes; result, source and err before ready closes.
type call struct {
	valueType           reflect.Type
	staleReady          chan struct{}
	ready               chan struct{}
	done                chan struct{} // closed after the fill
	stale, result       *entry
	staleSource, source Source
	err                 error
}

func newCall(valueType reflect.Type) *call {
	return &call{valueType: valueType, staleReady: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{})}
}

func (call *call) offerStale(e *entry, source Source) {
	if call.stale == nil {
		call.stale, call.staleSource = e, source
		close(call.staleReady)
	}
}

func (call *call) finish(result *entry, source Source, err error) {
	call.result, call.source, call.err = result, source, err
	close(call.ready)
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// startCall joins the reusable call of redisKey or starts one.
func (c *Cache) startCall[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), allowStale bool) *call {
	c.mu.Lock()
	defer c.mu.Unlock()
	now, valueType := time.Now(), reflect.TypeFor[T]()
	if existing := c.calls[redisKey]; existing != nil && existing.valueType == valueType {
		// A completed call that is no longer reusable may still be filling.
		// Replace it without disturbing its waiters.
		if !closed(existing.ready) || existing.err == nil && existing.result.usable(now) && (allowStale || existing.result.fresh(now)) {
			return existing
		}
	}
	call := newCall(valueType)
	if c.closed() {
		call.finish(nil, Local, ErrClosed)
		close(call.done)
		return call
	}
	if e := c.lookup[T](redisKey, now); e != nil {
		if e.fresh(now) {
			call.finish(e, Local, nil)
			close(call.done)
			return call
		}
		call.offerStale(e, Local)
	}
	if !c.options.disabled {
		c.calls[redisKey] = call
	}
	// Loaders keep the caller's values but not its cancellation.
	go c.run(context.WithoutCancel(ctx), redisKey, ttl, load, call)
	return call
}

// wait blocks until the caller can take a value: a completed result first, then
// a usable stale value if allowed, also over an error.
func (c *Cache) wait(ctx context.Context, call *call, allowStale bool) (*entry, Source, bool, error) {
	var staleReady <-chan struct{}
	if allowStale {
		staleReady = call.staleReady
	}
	for {
		select {
		case <-staleReady:
			staleReady = nil
		case <-call.ready:
		case <-ctx.Done():
			return nil, Local, false, ctx.Err()
		case <-c.workCtx.Done():
			return nil, Local, false, ErrClosed
		}
		ready := closed(call.ready)
		if ready && call.err == nil {
			return call.result, call.source, !call.result.fresh(time.Now()), nil
		}
		if allowStale && closed(call.staleReady) && call.stale.usable(time.Now()) {
			return call.stale, call.staleSource, true, nil
		}
		if ready {
			return nil, Local, false, call.err
		}
	}
}

func (c *Cache) run[T any](ctx context.Context, redisKey string, ttl time.Duration, load func(context.Context) (T, error), call *call) {
	defer func() {
		// User loaders, MarshalJSON and UnmarshalJSON run on this goroutine.
		if r := recover(); r != nil {
			c.fail(call, fmt.Errorf("cache: load panic: %v", r))
		}
		c.mu.Lock()
		if c.calls[redisKey] == call {
			delete(c.calls, redisKey)
		}
		c.mu.Unlock()
		close(call.done)
	}()
	var cached *entry
	var marker string
	if !c.options.disabled {
		cached, marker = c.prepare[T](redisKey, call)
	}
	if c.closed() {
		call.finish(nil, Local, ErrClosed)
		return
	}
	if cached != nil {
		c.storeLocal(redisKey, call, cached)
		call.finish(cached, Redis, nil)
		return
	}
	value, body, err := c.loadEntry(ctx, ttl, load)
	if err != nil {
		c.fail(call, err)
		return
	}
	call.finish(value, Loader, nil)
	if !c.closed() {
		c.store(redisKey, call, value, body, ttl, marker)
	}
}

// fail ends the call with err. It reports err when callers may not see it.
func (c *Cache) fail(call *call, err error) {
	finished := closed(call.ready)
	if finished || call.stale != nil {
		c.report("load", err)
	}
	if !finished {
		call.finish(nil, Local, err)
	}
}

// prepare returns a fresh Redis value, or the marker that permits a fill.
func (c *Cache) prepare[T any](redisKey string, call *call) (*entry, string) {
	ctx, cancel := context.WithTimeout(c.workCtx, redisTimeout)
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
			call.offerStale(value, Redis)
		}
	}
	if c.closed() {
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
	defer context.AfterFunc(c.workCtx, cancel)()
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
		result.freshUntil = now.Add(time.Minute)
		result.serveUntil = result.freshUntil
	}
	return result, body, nil
}

// store fills Redis and then the local tier. A rejected fill is stored in neither.
func (c *Cache) store(redisKey string, call *call, value *entry, body []byte, ttl time.Duration, marker string) {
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
	c.storeLocal(redisKey, call, value)
}

// storeLocal stores e unless the call was detached by an invalidation or Close.
func (c *Cache) storeLocal(redisKey string, call *call, e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls[redisKey] == call {
		c.local.set(redisKey, e)
	}
}
