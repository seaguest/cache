package cache_test

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/seaguest/cache"
)

func ExampleNew() {
	rdb := redis.NewClient(&redis.Options{
		Addr:                  "localhost:6379",
		Protocol:              3,
		ClientSideCacheConfig: &redis.ClientSideCacheConfig{MaxMemoryBytes: 64 << 20},
		ContextTimeoutEnabled: true,
		DialTimeout:           100 * time.Millisecond,
		DialerRetries:         1,
		ReadTimeout:           100 * time.Millisecond,
		WriteTimeout:          100 * time.Millisecond,
		PoolTimeout:           100 * time.Millisecond,
		MaxRetries:            -1,
	})
	defer rdb.Close()
	c := cache.New(rdb)
	ctx := context.Background()
	value, err := c.Get(ctx, "tenant:resource", time.Minute, loadFromSource)
	_, _ = value, err
	_ = c.Delete(ctx, "tenant:resource")
}

func loadFromSource(context.Context) (string, error) { return "value", nil }
