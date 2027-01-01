package cache

import (
	"context"
	"time"

	"github.com/gomodule/redigo/redis"
)

// GetCachePolicy selects how a read handles a usable stale entry.
type GetCachePolicy int

const (
	// GetPolicyReturnExpired returns stale data and refreshes it asynchronously.
	GetPolicyReturnExpired GetCachePolicy = iota + 1
	// GetPolicyReloadOnExpiry waits for a fresh result.
	GetPolicyReloadOnExpiry
)

// Options holds client configuration. Prefer the corresponding Option functions.
type Options struct {
	Namespace string

	// Separator divides the metric object type from the remainder of a key.
	Separator string

	// CleanInterval controls local expired-entry cleanup.
	CleanInterval time.Duration

	// GetPolicy selects the default stale-read behavior.
	GetPolicy GetCachePolicy

	// Disabled bypasses cache reads; deletion still uses Redis.
	Disabled bool

	// RedisTTLFactor sets the ratio of shared retention to freshness TTL.
	RedisTTLFactor int

	// GetConn retrieves a connection owned by the caller-provided pool.
	GetConn func() redis.Conn

	// Metric holds the optional metric callback.
	Metric Metrics

	// OnError receives background and infrastructure errors.
	OnError func(ctx context.Context, err error)

	// DebugLog enables cache debug events without keys or values.
	DebugLog bool
}

// Option configures a client; GetPolicy may also be supplied per read.
type Option func(*Options)

// Namespace sets the Redis key namespace.
func Namespace(namespace string) Option {
	return func(o *Options) {
		o.Namespace = namespace
	}
}

// Separator sets the separator used for metric object types.
func Separator(separator string) Option {
	return func(o *Options) {
		o.Separator = separator
	}
}

// CleanInterval sets the expired local entry cleanup interval.
func CleanInterval(cleanInterval time.Duration) Option {
	return func(o *Options) {
		o.CleanInterval = cleanInterval
	}
}

// Disabled bypasses cache reads while preserving Delete.
func Disabled(disabled bool) Option {
	return func(o *Options) {
		o.Disabled = disabled
	}
}

// RedisTTLFactor sets shared retention as a multiple of the freshness TTL.
func RedisTTLFactor(redisTTLFactor int) Option {
	return func(o *Options) {
		o.RedisTTLFactor = redisTTLFactor
	}
}

// GetConn supplies Redis connections; the application owns the pool.
func GetConn(getConn func() redis.Conn) Option {
	return func(o *Options) {
		o.GetConn = getConn
	}
}

// OnMetric registers the v1 metric callback.
func OnMetric(onMetric func(key, objectType string, metricType string, count int, elapsedTime time.Duration)) Option {
	return func(o *Options) {
		o.Metric = Metrics{
			onMetric: onMetric,
		}
	}
}

// OnError registers a background and infrastructure error callback.
func OnError(onError func(ctx context.Context, err error)) Option {
	return func(o *Options) {
		o.OnError = onError
	}
}

// GetPolicy sets the stale-read policy.
func GetPolicy(getPolicy GetCachePolicy) Option {
	return func(o *Options) {
		o.GetPolicy = getPolicy
	}
}

// DebugLog enables debug events without logging keys or values.
func DebugLog(debugLog bool) Option {
	return func(o *Options) {
		o.DebugLog = debugLog
	}
}

func newOptions(opts ...Option) Options {
	opt := Options{}
	for _, o := range opts {
		o(&opt)
	}
	return opt
}
