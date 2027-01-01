package cache

import (
	"strings"
	"time"
)

const (
	MetricTypeGetMemHit       = "get_mem_hit"
	MetricTypeGetMemMiss      = "get_mem_miss"
	MetricTypeGetMemExpired   = "get_mem_expired"
	MetricTypeGetRedisHit     = "get_redis_hit"
	MetricTypeGetRedisMiss    = "get_redis_miss"
	MetricTypeGetRedisExpired = "get_redis_expired"
	MetricTypeGetCache        = "get_cache"
	MetricTypeLoad            = "load"
	MetricTypeAsyncLoad       = "async_load"
	MetricTypeSetMem          = "set_mem"
	MetricTypeSetRedis        = "set_redis"
	MetricTypeDeleteCache     = "del_cache"
	MetricTypeDeleteMem       = "del_mem"
	MetricTypeDeleteRedis     = "del_redis"
	MetricTypeCount           = "count"
	MetricTypeMemUsage        = "mem_usage"
)

type metrics struct {
	// keys are namespacedKey, need trim namespace
	namespace string

	separator string

	onMetric func(key, objectType string, metricType string, count int, elapsedTime time.Duration)
}

func (m metrics) observe() func(string, string, *error) {
	start := time.Now()
	return func(namespacedKey, metric string, err *error) {
		if m.onMetric == nil || (err != nil && *err != nil) {
			return
		}
		key := strings.TrimPrefix(namespacedKey, m.namespace+":")
		objectType := strings.SplitN(key, m.separator, 2)[0]
		m.onMetric(key, objectType, metric, 0, time.Since(start))
	}
}

func (m metrics) set(objectType, metric string, count int) {
	if m.onMetric == nil {
		return
	}
	m.onMetric("*", objectType, metric, count, 0)
}
