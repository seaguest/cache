package cache_test

import (
	"context"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/seaguest/cache"
)

func ExampleNew() {
	pool := &redis.Pool{MaxIdle: 4, MaxActive: 16, Wait: false,
		Dial: func() (redis.Conn, error) { return redis.Dial("tcp", "localhost:6379") },
	}
	defer pool.Close()
	c := cache.New(cache.GetConn(pool.Get))
	defer c.Close()
	ctx := context.Background()
	var value string
	_ = c.GetObject(ctx, "tenant:resource", &value, time.Minute, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		return loadFromSource(loadCtx)
	})
	_ = c.Delete(ctx, "tenant:resource")
}

func loadFromSource(context.Context) (string, error) { return "value", nil }
