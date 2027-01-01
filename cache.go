package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/seaguest/deepcopy"
	"google.golang.org/protobuf/proto"
)

// ErrInvalidTTL indicates a negative, fractional-second, or overflowing TTL.
var ErrInvalidTTL = errors.New("invalid ttl, must be non-negative whole seconds")
var errClosed = errors.New("cache: closed")

const defaultNamespace = "default"

// Cache is a read-through cache with shared invalidation.
type Cache interface {
	// GetObject returns the cached object or calls load on a miss.
	GetObject(ctx context.Context, key string, dst any, ttl time.Duration, load func() (any, error), opts ...Option) error
	// Delete invalidates key across cache instances.
	Delete(ctx context.Context, key string) error
	// Close stops cache-owned background work.
	Close() error
}

type client struct {
	options   options
	mem       *local
	metric    metrics
	logger    *slog.Logger
	mu        sync.Mutex
	loads     map[string]*load
	closed    bool
	done      chan struct{}
	watchDone chan struct{}
	closeOnce sync.Once
}

// New constructs a cache. GetConn is required and the caller owns its pool.
func New(options ...Option) Cache {
	opts := newOptions(options...)
	if opts.namespace == "" {
		opts.namespace = defaultNamespace
	}
	if opts.separator == "" {
		opts.separator = "#"
	}
	if opts.redisTTLFactor == 0 {
		opts.redisTTLFactor = 4
	}
	if opts.redisTTLFactor < 1 {
		panic("RedisTTLFactor must be positive")
	}
	if opts.cleanInterval == 0 {
		opts.cleanInterval = 10 * time.Second
	} else if opts.cleanInterval < time.Second {
		panic("CleanInterval must be second at least")
	}
	if opts.getConn == nil {
		panic("GetConn is nil")
	}
	c := &client{options: opts, mem: newLocal(), loads: make(map[string]*load), done: make(chan struct{})}
	if opts.debugLog {
		c.logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	c.metric = opts.metric
	c.metric.namespace = opts.namespace
	c.metric.separator = opts.separator
	if !opts.disabled {
		c.watchDone = make(chan struct{})
		go c.runJanitor()
		go c.watchInvalidations()
	}
	return c
}

func (c *client) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		close(c.done)
		c.loads = make(map[string]*load)
		c.mem.clear()
		c.mu.Unlock()
	})
	return nil
}

func (c *client) namespacedKey(key string) string { return c.options.namespace + ":" + key }
func (c *client) deleteChannel() string           { return c.options.namespace + ":delete_channel" }
func (c *client) runJanitor() {
	t := time.NewTicker(c.options.cleanInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			stats := c.mem.clean(now, c.options.namespace, c.options.separator, c.metric.onMetric != nil)
			for kind, stat := range stats {
				c.metric.set(kind, MetricTypeCount, stat.count)
				c.metric.set(kind, MetricTypeMemUsage, stat.bytes)
			}
		}
	}
}

func validTarget(dst any) (reflect.Type, error) {
	v := reflect.ValueOf(dst)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
		return nil, errors.New("cache: dst must be a non-nil pointer")
	}
	return v.Elem().Type(), nil
}

func copyValue(src any, dst any) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("cache: copy: %v", v)
		}
	}()
	t, err := validTarget(dst)
	if err != nil {
		return err
	}
	tmp := reflect.New(t)
	if src != nil {
		if pm, ok := src.(proto.Message); ok && !reflect.ValueOf(pm).IsNil() {
			if target, ok := dst.(proto.Message); ok && reflect.TypeOf(pm) == reflect.TypeOf(target) {
				proto.Reset(target)
				proto.Merge(target, pm)
				return nil
			}
			copied := reflect.ValueOf(proto.Clone(pm))
			if copied.Type().AssignableTo(t) {
				tmp.Elem().Set(copied)
			} else if copied.Kind() == reflect.Pointer && copied.Elem().Type().AssignableTo(t) {
				tmp.Elem().Set(copied.Elem())
			} else {
				return fmt.Errorf("cache: cannot assign %v to %v", copied.Type(), t)
			}
		} else if err = deepcopy.CopyTo(src, tmp.Interface()); err != nil {
			return err
		}
	}
	reflect.ValueOf(dst).Elem().Set(tmp.Elem())
	return nil
}

func (c *client) GetObject(ctx context.Context, key string, dst any, ttl time.Duration, loader func() (any, error), options ...Option) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	target, err := validTarget(dst)
	if err != nil {
		return err
	}
	if loader == nil {
		return errors.New("cache: nil loader")
	}
	if ttl < 0 || ttl%time.Second != 0 || (ttl > 0 && int64(ttl) > math.MaxInt64/int64(c.options.redisTTLFactor)) {
		return ErrInvalidTTL
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errClosed
	}
	c.mu.Unlock()
	if c.options.disabled {
		type loadResult struct {
			value any
			err   error
		}
		result := make(chan loadResult, 1)
		go func() { value, err := callLoader(loader); result <- loadResult{value, err} }()
		select {
		case got := <-result:
			if err := ctx.Err(); err != nil {
				return err
			}
			if got.err != nil {
				return got.err
			}
			return copyValue(got.value, dst)
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return errClosed
		}
	}
	namespaced := c.namespacedKey(key)
	defer c.metric.observe()(namespaced, MetricTypeGetCache, &err)
	allowStale := c.options.allowStale
	if len(options) > 0 {
		readOptions := c.options
		for _, option := range options {
			option(&readOptions)
		}
		allowStale = readOptions.allowStale
	}
	now := time.Now()
	current := c.localGet(namespaced)
	if current != nil && current.usable(now) && current.fresh(now) {
		if c.logger != nil {
			c.logger.Debug("cache lookup", "result", "local_hit")
		}
		return copyValue(current.value, dst)
	}
	if c.logger != nil {
		c.logger.Debug("cache lookup", "result", "local_miss_or_stale")
	}
	if current != nil && current.usable(now) && allowStale {
		work := c.startLoad(namespaced, target, ttl, loader, true)
		select {
		case <-work.ready:
			if work.err == nil {
				return copyValue(work.result.value, dst)
			}
		default:
		}
		if current.usable(time.Now()) {
			work.markAsync(c, namespaced)
			return copyValue(current.value, dst)
		}
		return c.waitLoad(ctx, namespaced, work, dst, true)
	}
	work := c.startLoad(namespaced, target, ttl, loader, allowStale)
	return c.waitLoad(ctx, namespaced, work, dst, allowStale)
}

func callLoader(load func() (any, error)) (value any, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("cache: loader panic: %v", v)
		}
	}()
	return load()
}

func (c *client) localGet(key string) *entry {
	var metric string
	observe := c.metric.observe()
	defer func() { observe(key, metric, nil) }()
	e := c.mem.get(key)
	if e == nil {
		metric = MetricTypeGetMemMiss
	} else if e.fresh(time.Now()) {
		metric = MetricTypeGetMemHit
	} else {
		metric = MetricTypeGetMemExpired
	}
	return e
}
