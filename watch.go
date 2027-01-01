package cache

import (
	"errors"
	"time"

	"github.com/gomodule/redigo/redis"
)

func (c *client) watchInvalidations() {
	defer close(c.watchDone)
	for {
		select {
		case <-c.done:
			return
		default:
		}
		conn := c.options.GetConn()
		if conn == nil {
			c.report("acquire subscription", errors.New("nil Redis connection"))
			if !c.waitReconnect() {
				return
			}
			continue
		}
		select {
		case <-c.done:
			conn.Close()
			return
		default:
		}
		ps := redis.PubSubConn{Conn: conn}
		err := ps.Subscribe(c.deleteChannel())
		if err == nil {
			err = c.receiveInvalidations(ps)
		}
		conn.Close()
		if err != nil {
			c.report("subscribe", err)
		}
		if !c.waitReconnect() {
			return
		}
	}
}

func (c *client) waitReconnect() bool {
	t := time.NewTimer(time.Second)
	defer t.Stop()
	select {
	case <-c.done:
		return false
	case <-t.C:
		return true
	}
}

func (c *client) receiveInvalidations(ps redis.PubSubConn) error {
	stop := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				_ = ps.Unsubscribe()
				return
			case <-stop:
				return
			case <-t.C:
				if err := ps.Ping(""); err != nil {
					return
				}
			}
		}
	}()
	defer func() { close(stop); <-finished }()
	for {
		switch v := ps.ReceiveWithTimeout(25 * time.Second).(type) {
		case redis.Subscription:
			if v.Kind == "subscribe" {
				c.mu.Lock()
				c.mem.clear()
				c.loads = make(map[string]*load)
				c.mu.Unlock()
			}
			if v.Kind == "unsubscribe" {
				return nil
			}
		case redis.Message:
			c.invalidate(string(v.Data))
		case error:
			return v
		}
	}
}
