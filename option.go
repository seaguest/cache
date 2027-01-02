package cache

import "time"

type options struct {
	namespace      string
	disabled       bool
	redisTTLFactor int
	loadTimeout    time.Duration
	onRead         func(key string, source Source, stale bool)
	onError        func(err error)
}

// Option configures a Cache.
type Option func(*options)

// Namespace sets the Redis key namespace.
func Namespace(namespace string) Option {
	return func(o *options) { o.namespace = namespace }
}

// Disabled calls the loader on every Get and stores nothing. Delete still works.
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

// OnError registers a callback for Redis, record and load errors. Each failed
// load is reported once and also returned to the callers that wait for it.
func OnError(onError func(err error)) Option {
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
