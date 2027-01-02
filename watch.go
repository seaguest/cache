package cache

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// watchInvalidations runs until Close. It does not use PubSub's channel, which
// reads without a deadline and only writes pings: a connection that dies
// silently would not be replaced until TCP gave up, and Deletes would be missed.
func (c *Cache) watchInvalidations() {
	for {
		if c.ctx.Err() != nil {
			return
		}
		ps := c.rdb.Subscribe(c.ctx, c.deleteChannel())
		finished := make(chan struct{})
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-c.ctx.Done():
					_ = ps.Close()
					return
				case <-finished:
					return
				case <-ticker.C:
					_ = ps.Ping(context.Background())
				}
			}
		}()
		err := c.receiveInvalidations(ps)
		close(finished)
		_ = ps.Close()
		if c.ctx.Err() != nil {
			return
		}
		c.report("subscribe", err)
		timer := time.NewTimer(time.Second)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Cache) receiveInvalidations(ps *redis.PubSub) error {
	for {
		msg, err := ps.ReceiveTimeout(context.Background(), 25*time.Second)
		if err != nil {
			return err
		}
		switch v := msg.(type) {
		case *redis.Subscription:
			if v.Kind == "subscribe" {
				c.mu.Lock()
				c.local.clear()
				clear(c.flights)
				c.mu.Unlock()
			}
		case *redis.Message:
			c.invalidate(v.Payload)
		}
	}
}
