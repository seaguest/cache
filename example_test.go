package cache_test

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/seaguest/cache"
)

func ExampleNew() {
	rdb := redis.NewClient(&redis.Options{Addr: "localhost:6379", ContextTimeoutEnabled: true, MaxRetries: -1})
	defer rdb.Close()
	c := cache.New(rdb)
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
