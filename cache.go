package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/seaguest/deepcopy"
	"google.golang.org/protobuf/proto"
)

// ErrIllegalTTL indicates a negative, fractional-second, or overflowing TTL.
var ErrIllegalTTL = errors.New("illegal ttl, must be non-negative whole seconds")
var errClosed = errors.New("cache: closed")

const defaultNamespace = "default"

// Cache is a read-through cache with shared invalidation.
type Cache interface {
	// GetObject returns the cached object or calls load on a miss.
	GetObject(ctx context.Context, key string, dst any, ttl time.Duration, load func() (any, error), opts ...Option) error
	// Delete invalidates key across cache instances.
	Delete(ctx context.Context, key string) error
}

type client struct {
	options   Options
	mem       *local
	metric    Metrics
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
	if opts.Namespace == "" {
		opts.Namespace = defaultNamespace
	}
	if opts.Separator == "" {
		opts.Separator = "#"
	}
	if opts.RedisTTLFactor == 0 {
		opts.RedisTTLFactor = 4
	}
	if opts.RedisTTLFactor < 1 {
		panic("RedisTTLFactor must be positive")
	}
	if opts.GetPolicy == 0 {
		opts.GetPolicy = GetPolicyReturnExpired
	}
	if opts.CleanInterval == 0 {
		opts.CleanInterval = 10 * time.Second
	} else if opts.CleanInterval < time.Second {
		panic("CleanInterval must be second at least")
	}
	if opts.GetConn == nil {
		panic("GetConn is nil")
	}
	c := &client{options: opts, mem: newLocal(), loads: make(map[string]*load), done: make(chan struct{})}
	if opts.DebugLog {
		c.logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	c.metric = opts.Metric
	c.metric.namespace = opts.Namespace
	c.metric.separator = opts.Separator
	if !opts.Disabled {
		c.watchDone = make(chan struct{})
		go c.runJanitor()
		go c.watchInvalidations()
	}
	return c
}

// Close stops cache-owned background work. External implementations without Close are unchanged.
func Close(c Cache) error {
	if closer, ok := c.(io.Closer); ok {
		return closer.Close()
	}
	return nil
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

func (c *client) namespacedKey(key string) string { return c.options.Namespace + ":" + key }
func (c *client) deleteChannel() string           { return c.options.Namespace + ":delete_channel" }
func (c *client) runJanitor() {
	t := time.NewTicker(c.options.CleanInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			stats := c.mem.clean(now, c.options.Namespace, c.options.Separator, c.metric.onMetric != nil)
			for kind, stat := range stats {
				c.metric.Set(kind, MetricTypeCount, stat.count)
				c.metric.Set(kind, MetricTypeMemUsage, stat.bytes)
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
	if ttl < 0 || ttl%time.Second != 0 || (ttl > 0 && int64(ttl) > math.MaxInt64/int64(c.options.RedisTTLFactor)) {
		return ErrIllegalTTL
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errClosed
	}
	c.mu.Unlock()
	if c.options.Disabled {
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
	defer c.metric.Observe()(namespaced, MetricTypeGetCache, &err)
	policy := newOptions(options...).GetPolicy
	if policy == 0 {
		policy = c.options.GetPolicy
	}
	if policy != GetPolicyReturnExpired && policy != GetPolicyReloadOnExpiry {
		return errors.New("cache: invalid get policy")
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
	if current != nil && current.usable(now) && policy == GetPolicyReturnExpired {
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
	work := c.startLoad(namespaced, target, ttl, loader, policy == GetPolicyReturnExpired)
	return c.waitLoad(ctx, namespaced, work, dst, policy == GetPolicyReturnExpired)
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
	defer c.metric.Observe()(key, &metric, nil)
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

// DeleteFromMem invalidates only this instance; retained for existing test helpers.
func (c *client) DeleteFromMem(key string) { c.invalidate(c.namespacedKey(key)) }

// DeleteFromRedis removes only the shared entry; retained for existing test helpers.
func (c *client) DeleteFromRedis(key string) error {
	name := c.namespacedKey(key)
	var err error
	defer c.metric.Observe()(name, MetricTypeDeleteRedis, &err)
	_, err = c.redisDo(context.Background(), "DEL", name)
	return err
}
