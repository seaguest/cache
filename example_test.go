package cache_test

import (
	"context"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/seaguest/cache"
)

type mockCache struct{}

func (mockCache) GetObject(context.Context, string, any, time.Duration, func() (any, error), ...cache.Option) error {
	return nil
}
func (mockCache) Delete(context.Context, string) error { return nil }

var _ cache.Cache = mockCache{}

func ExampleNew() {
	pool := &redis.Pool{MaxIdle: 4, MaxActive: 16, Wait: false,
		Dial: func() (redis.Conn, error) { return redis.Dial("tcp", "localhost:6379") },
	}
	defer pool.Close()
	c := cache.New(cache.GetConn(pool.Get))
	defer cache.Close(c)
	ctx := context.Background()
	var value string
	_ = c.GetObject(ctx, "tenant:resource:v1", &value, time.Minute, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		return loadFromSource(loadCtx)
	})
	_ = c.Delete(ctx, "tenant:resource:v1")
}

func loadFromSource(context.Context) (string, error) { return "value", nil }
