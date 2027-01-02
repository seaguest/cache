package cache

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
)

// Retain a small number of warm stacks for Redis reads. This caps idle
// goroutines only. Every load can start immediately, even from another loader.
const maxIdleLoads = 16

type loadRequest struct {
	key    string
	target reflect.Type
	ttl    time.Duration
	loader func() (any, error)
	work   *load
}

type load struct {
	asyncOnce  sync.Once
	async      atomic.Bool
	asyncStart time.Time
	staleReady chan struct{}
	ready      chan struct{}
	done       chan struct{}
	stale      *entry
	result     *entry
	err        error
}

func (w *load) publish(value *entry, err error) { w.result = value; w.err = err; close(w.ready) }
func (c *client) startLoad(key string, target reflect.Type, ttl time.Duration, loader func() (any, error), allowStale bool) *load {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.loads[key]; existing != nil {
		select {
		case <-existing.ready:
			now := time.Now()
			reusable := existing.err == nil && existing.result != nil && existing.result.usable(now) && (allowStale || existing.result.fresh(now))
			if reusable {
				return existing
			}
			// A completed result is no longer valid for this caller. Its fill may
			// still be running, so detach it without disturbing its waiters.
		default:
			return existing
		}
	}
	work := &load{staleReady: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{})}
	work.asyncStart = c.metric.start()
	if c.closed {
		work.publish(nil, errClosed)
		close(work.done)
		return work
	}
	if e := c.mem.get(key); e != nil {
		now := time.Now()
		if e.usable(now) && e.fresh(now) {
			work.publish(e, nil)
			close(work.done)
			return work
		}
	}
	c.loads[key] = work
	request := loadRequest{key: key, target: target, ttl: ttl, loader: loader, work: work}
	select {
	case c.loadHandoff <- request:
	default:
		go c.runLoads(request)
	}
	return work
}

func (c *client) install(key string, w *load, e *entry) {
	started := c.metric.start()
	c.mu.Lock()
	installed := !c.closed && c.loads[key] == w
	if installed {
		installed = c.mem.set(key, e)
	}
	c.mu.Unlock()
	if installed {
		c.metric.finish(key, MetricTypeSetMem, nil, started)
	}
}

func (c *client) runLoads(request loadRequest) {
	// Shared loads must not inherit the first caller's profiling labels.
	pprof.SetGoroutineLabels(c.workCtx)
	for {
		c.runLoad(request.key, request.target, request.ttl, request.loader, request.work)
		request = loadRequest{} // Drop the previous loader and result before going idle.
		if c.idleLoads.Add(1) > maxIdleLoads {
			c.idleLoads.Add(-1)
			return
		}
		select {
		case request = <-c.loadHandoff:
			c.idleLoads.Add(-1)
		case <-c.workCtx.Done():
			c.idleLoads.Add(-1)
			return
		}
	}
}

func (c *client) runLoad(key string, target reflect.Type, ttl time.Duration, loader func() (any, error), work *load) {
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("cache: load panic: %v", r)
			select {
			case <-work.ready:
				c.report("fill", err)
			default:
				work.publish(nil, err)
			}
		}
		c.mu.Lock()
		if c.loads[key] == work {
			delete(c.loads, key)
		}
		c.mu.Unlock()
		close(work.done)
		work.observeAsync(c, key)
	}()
	existing, marker := c.prepareLoad(key, target, work)
	select {
	case <-c.workCtx.Done():
		work.publish(nil, errClosed)
		return
	default:
	}
	if existing != nil {
		c.install(key, work, existing)
		work.publish(existing, nil)
		return
	}
	value, body, err := c.loadEntry(key, target, ttl, loader)
	if err != nil {
		work.publish(nil, err)
		return
	}
	work.publish(value, nil)
	select {
	case <-c.workCtx.Done():
		return
	default:
	}
	c.completeFill(key, work, value, body, ttl, marker)
}

func (c *client) prepareLoad(key string, target reflect.Type, work *load) (*entry, string) {
	ctx, cancel := context.WithTimeout(c.workCtx, redisTimeout)
	defer cancel()
	value, err := c.readRedis(ctx, key, target)
	if err != nil {
		c.report("read Redis", err)
	} else if value != nil {
		now := time.Now()
		if value.usable(now) {
			if value.fresh(now) {
				return value, ""
			}
			work.stale = value
			close(work.staleReady)
		}
	}
	if err != nil && !errors.Is(err, errInvalidRecord) {
		return nil, ""
	}
	select {
	case <-c.workCtx.Done():
		return nil, ""
	default:
	}
	marker, value, err := c.claim(ctx, key, target)
	if err != nil {
		if !errors.Is(err, errInvalidRecord) {
			c.report("claim Redis fill", err)
			return nil, ""
		}
	}
	if value != nil {
		now := time.Now()
		if value.usable(now) && value.fresh(now) {
			return value, ""
		}
	}
	return nil, marker
}

func (c *client) loadEntry(key string, target reflect.Type, ttl time.Duration, loader func() (any, error)) (*entry, []byte, error) {
	started := c.metric.start()
	value, err := callLoader(loader)
	c.metric.finish(key, MetricTypeLoad, &err, started)
	if err != nil {
		c.report("load source", err)
		return nil, nil, err
	}
	if err = validateValue(value, target); err != nil {
		return nil, nil, err
	}
	value = normalizeValue(value)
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

func (c *client) completeFill(key string, work *load, value *entry, body []byte, ttl time.Duration, marker string) {
	if marker == "" {
		c.install(key, work, value)
		return
	}
	var deadline time.Time
	if ttl > 0 {
		deadline = value.serveUntil
	}
	accepted, err := c.fillRedis(key, marker, body, value.freshUntil, deadline)
	if err != nil {
		c.report("write Redis", err)
		c.install(key, work, value)
		return
	}
	if accepted && value.usable(time.Now()) {
		c.install(key, work, value)
	}
}

// storedValue returns the value L1 keeps. An ordinary value is decoded from the
// JSON written to Redis, so an L1 hit and a Redis hit return the same content.
func storedValue(value any, payload []byte) (any, error) {
	if value == nil {
		return nil, nil
	}
	if message, ok := value.(proto.Message); ok {
		return proto.Clone(message), nil
	}
	decoded, err := decodeValue(payload, reflect.TypeOf(value))
	if err != nil {
		return nil, fmt.Errorf("cache: value does not survive JSON: %w", err)
	}
	return decoded, nil
}

func validateValue(src any, target reflect.Type) error {
	if src == nil {
		return nil
	}
	value := reflect.ValueOf(src)
	if value.Type().AssignableTo(target) {
		return nil
	}
	if value.Kind() == reflect.Pointer && target.Kind() != reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	} else if value.Kind() != reflect.Pointer && target.Kind() == reflect.Pointer {
		if reflect.PointerTo(value.Type()).AssignableTo(target) {
			return nil
		}
	}
	if value.Type().AssignableTo(target) {
		return nil
	}
	return fmt.Errorf("cache: cannot assign %v to %v", value.Type(), target)
}

func (c *client) waitLoad(ctx context.Context, key string, work *load, dst any, allowStale bool) error {
	if allowStale {
		select {
		case <-work.staleReady:
		case <-work.ready:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.workCtx.Done():
			return errClosed
		}
		// A completed fresh value wins. A usable stale value wins over a load error.
		select {
		case <-work.ready:
			if work.err == nil {
				return copyValue(work.result.value, dst)
			}
			if work.stale != nil && work.stale.usable(time.Now()) {
				work.markAsync(c, key)
				return copyValue(work.stale.value, dst)
			}
			return work.err
		default:
			if work.stale != nil && work.stale.usable(time.Now()) {
				work.markAsync(c, key)
				return copyValue(work.stale.value, dst)
			}
		}
	}
	select {
	case <-work.ready:
		if work.err != nil {
			return work.err
		}
		return copyValue(work.result.value, dst)
	case <-ctx.Done():
		return ctx.Err()
	case <-c.workCtx.Done():
		return errClosed
	}
}

func (w *load) markAsync(c *client, key string) {
	if w.asyncStart.IsZero() {
		return
	}
	w.async.Store(true)
	select {
	case <-w.done:
		w.observeAsync(c, key)
	default:
	}
}

func (w *load) observeAsync(c *client, key string) {
	if !w.async.Load() || w.asyncStart.IsZero() {
		return
	}
	select {
	case <-c.workCtx.Done():
		return
	default:
	}
	w.asyncOnce.Do(func() { c.metric.finish(key, MetricTypeAsyncLoad, nil, w.asyncStart) })
}
