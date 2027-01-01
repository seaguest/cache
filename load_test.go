package cache

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestLoadHandoffAndClose(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	target := reflect.TypeFor[string]()
	loader := func() (any, error) { return "value", nil }
	c.startLoad(c.namespacedKey("warm"), target, time.Minute, loader, false)

	// Use a blocking send here so the test exercises the handoff path even
	// when the warm load has finished and is still returning to its receive.
	work := &load{staleReady: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{})}
	select {
	case c.loadHandoff <- loadRequest{key: c.namespacedKey("reused"), target: target, ttl: time.Minute, loader: loader, work: work}:
	case <-ctx.Done():
		t.Fatal("completed load did not accept another request")
	}
	var value string
	if err := c.waitLoad(ctx, "reused", work, &value, false); err != nil || value != "value" {
		t.Fatalf("reused load = %q, %v", value, err)
	}
	waitIdle := func(want int32) {
		t.Helper()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for c.idleLoads.Load() != want {
			select {
			case <-ctx.Done():
				t.Fatalf("idle loads = %d, want %d", c.idleLoads.Load(), want)
			case <-tick.C:
			}
		}
	}
	waitIdle(1)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	waitIdle(0)
}

func TestBusyLoadsDoNotDelayOtherKeys(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{}, maxIdleLoads)
	block := func() (any, error) {
		started <- struct{}{}
		<-release
		return "unused", nil
	}
	for i := range maxIdleLoads {
		c.startLoad(c.namespacedKey(fmt.Sprintf("busy-%d", i)), reflect.TypeFor[string](), time.Minute, block, false)
	}
	for range maxIdleLoads {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("busy loads did not all start")
		}
	}

	key := c.namespacedKey("outer")
	c.mem.set(key, &entry{value: "stale", size: 5, freshUntil: time.Now().Add(-time.Second), serveUntil: time.Now().Add(time.Minute)})
	nested := make(chan error, 1)
	outerLoader := func() (any, error) {
		var value string
		err := c.GetObject(ctx, "inner", &value, time.Minute, func() (any, error) { return "inner", nil })
		if err == nil && value != "inner" {
			err = fmt.Errorf("nested value = %q", value)
		}
		nested <- err
		<-release
		return "fresh", nil
	}
	var value string
	if err := c.GetObject(ctx, "outer", &value, time.Minute, outerLoader); err != nil || value != "stale" {
		t.Fatalf("default stale = %q, %v", value, err)
	}
	select {
	case err := <-nested:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("nested load did not complete while all other loaders were blocked")
	}

	cancelCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	cancelStarted := make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		var value string
		returned <- c.GetObject(cancelCtx, "cancel", &value, time.Minute, func() (any, error) {
			close(cancelStarted)
			<-release
			return "late", nil
		})
	}()
	select {
	case <-cancelStarted:
	case <-ctx.Done():
		t.Fatal("cancellable load did not start")
	}
	cancelWait()
	select {
	case err := <-returned:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellable waiter returned %v", err)
		}
	case <-ctx.Done():
		t.Fatal("cancellable waiter is blocked on its loader")
	}
}
