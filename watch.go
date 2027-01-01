package cache

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

func (c *client) watchInvalidations() {
	defer close(c.watchDone)
	for {
		select {
		case <-c.workCtx.Done():
			return
		default:
		}
		ps := c.rdb.Subscribe(c.workCtx, c.deleteChannel())
		finished := make(chan struct{})
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-c.workCtx.Done():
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
		select {
		case <-c.workCtx.Done():
			return
		default:
		}
		c.report("subscribe", err)
		timer := time.NewTimer(time.Second)
		select {
		case <-c.workCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *client) receiveInvalidations(ps *redis.PubSub) error {
	for {
		msg, err := ps.ReceiveTimeout(context.Background(), 25*time.Second)
		if err != nil {
			return err
		}
		switch v := msg.(type) {
		case *redis.Subscription:
			if v.Kind == "subscribe" {
				c.mu.Lock()
				c.mem.clear()
				c.loads = make(map[string]*load)
				c.mu.Unlock()
			}
		case *redis.Message:
			c.invalidate(v.Payload)
		}
	}
}
