package cache

import (
	"context"
	"time"

	"github.com/gomodule/redigo/redis"
)

type options struct {
	namespace string

	// Separator divides the metric object type from the remainder of a key.
	separator string

	// CleanInterval controls local expired-entry cleanup.
	cleanInterval time.Duration

	allowStale bool

	// Disabled bypasses cache reads; deletion still uses Redis.
	disabled bool

	// RedisTTLFactor sets the ratio of shared retention to freshness TTL.
	redisTTLFactor int

	// GetConn retrieves a connection owned by the caller-provided pool.
	getConn func() redis.Conn

	// Metric holds the optional metric callback.
	metric metrics

	// OnError receives background and infrastructure errors.
	onError func(ctx context.Context, err error)

	// DebugLog enables cache debug events without keys or values.
	debugLog bool
}

// Option configures a client. AllowStale may also be supplied per read.
type Option func(*options)

// Namespace sets the Redis key namespace.
func Namespace(namespace string) Option {
	return func(o *options) {
		o.namespace = namespace
	}
}

// Separator sets the separator used for metric object types.
func Separator(separator string) Option {
	return func(o *options) {
		o.separator = separator
	}
}

// CleanInterval sets the expired local entry cleanup interval.
func CleanInterval(cleanInterval time.Duration) Option {
	return func(o *options) {
		o.cleanInterval = cleanInterval
	}
}

// Disabled bypasses cache reads while preserving Delete.
func Disabled(disabled bool) Option {
	return func(o *options) {
		o.disabled = disabled
	}
}

// RedisTTLFactor sets shared retention as a multiple of the freshness TTL.
func RedisTTLFactor(redisTTLFactor int) Option {
	return func(o *options) {
		o.redisTTLFactor = redisTTLFactor
	}
}

// GetConn supplies Redis connections; the application owns the pool.
func GetConn(getConn func() redis.Conn) Option {
	return func(o *options) {
		o.getConn = getConn
	}
}

// OnMetric registers a metric callback.
func OnMetric(onMetric func(key, objectType string, metricType string, count int, elapsedTime time.Duration)) Option {
	return func(o *options) {
		o.metric = metrics{
			onMetric: onMetric,
		}
	}
}

// OnError registers a background and infrastructure error callback.
func OnError(onError func(ctx context.Context, err error)) Option {
	return func(o *options) {
		o.onError = onError
	}
}

// AllowStale controls whether a read may return a usable stale value.
func AllowStale(allow bool) Option {
	return func(o *options) { o.allowStale = allow }
}

// DebugLog enables debug events without logging keys or values.
func DebugLog(debugLog bool) Option {
	return func(o *options) {
		o.debugLog = debugLog
	}
}

func newOptions(opts ...Option) options {
	opt := options{allowStale: true}
	for _, o := range opts {
		o(&opt)
	}
	return opt
}
