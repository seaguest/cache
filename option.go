package cache

import (
	"context"
	"time"
)

type options struct {
	namespace      string
	disabled       bool
	redisTTLFactor int
	loadTimeout    time.Duration
	onRead         func(key string, source Source, stale bool)
	onError        func(ctx context.Context, err error)
}

// Option configures a Cache.
type Option func(*options)

// Namespace sets the Redis key namespace.
func Namespace(namespace string) Option {
	return func(o *options) { o.namespace = namespace }
}

// Disabled bypasses cache reads while preserving Delete.
func Disabled(disabled bool) Option {
	return func(o *options) { o.disabled = disabled }
}

// RedisTTLFactor sets shared retention as a multiple of the freshness TTL.
func RedisTTLFactor(redisTTLFactor int) Option {
	return func(o *options) { o.redisTTLFactor = redisTTLFactor }
}

// LoadTimeout bounds each loader call. The default is 10 seconds.
func LoadTimeout(timeout time.Duration) Option {
	return func(o *options) { o.loadTimeout = timeout }
}

// OnRead registers a callback for each successful Get.
func OnRead(onRead func(key string, source Source, stale bool)) Option {
	return func(o *options) { o.onRead = onRead }
}

// OnError registers a background and infrastructure error callback. A loader
// error is returned to the waiting callers and is reported here only when a
// stale value may have hidden it. If every caller gave up before the loader
// failed, it is neither returned nor reported, so a loader that must log its
// errors should do so itself.
func OnError(onError func(ctx context.Context, err error)) Option {
	return func(o *options) { o.onError = onError }
}

type getOptions struct{ allowStale bool }

// GetOption configures one Get.
type GetOption func(*getOptions)

// AllowStale controls whether a read may return a usable stale value. The
// default is true.
func AllowStale(allow bool) GetOption {
	return func(o *getOptions) { o.allowStale = allow }
}
