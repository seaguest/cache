package cache

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
	"google.golang.org/protobuf/types/known/structpb"
)

type benchSample struct {
	Name   string
	Nested map[string][]string
}

// BenchmarkL1 measures cached GetObject calls.
func BenchmarkL1(b *testing.B) {
	for _, size := range []int{1024, 10240} {
		for _, kind := range []string{"json", "proto"} {
			b.Run(fmt.Sprintf("%s/%d", kind, size), func(b *testing.B) {
				var value any
				if kind == "proto" {
					value, _ = structpb.NewStruct(map[string]any{"value": strings.Repeat("a", size)})
				} else {
					value = &benchSample{Name: "sample", Nested: map[string][]string{"value": {strings.Repeat("a", size)}}}
				}
				c, _ := newTestClient()
				defer c.Close()
				key := c.namespacedKey("item")
				c.mem.set(key, &entry{value: value, size: size, freshUntil: time.Now().Add(time.Hour), serveUntil: time.Now().Add(time.Hour)})
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var err error
					if kind == "proto" {
						var dst structpb.Struct
						err = c.GetObject(context.Background(), "item", &dst, time.Hour, func() (any, error) { panic("unexpected load") })
					} else {
						var dst benchSample
						err = c.GetObject(context.Background(), "item", &dst, time.Hour, func() (any, error) { panic("unexpected load") })
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkFault measures immediate Redis failure and source fallback.
func BenchmarkFault(b *testing.B) {
	c, s := newTestClient()
	defer c.Close()
	s.fail = true
	var loads atomic.Int64
	loader := func() (any, error) { loads.Add(1); return "value", nil }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("fault:%d", i)
		var value string
		if err := c.GetObject(context.Background(), key, &value, time.Minute, loader); err != nil {
			b.Fatal(err)
		}
		waitFill(c, key)
	}
	b.StopTimer()
	s.mu.Lock()
	calls := s.calls
	s.mu.Unlock()
	b.ReportMetric(float64(calls)/float64(b.N), "redis_calls/op")
	b.ReportMetric(float64(loads.Load())/float64(b.N), "source/op")
}

// BenchmarkColdBatch measures one eight-caller cold burst per iteration.
func BenchmarkColdBatch(b *testing.B) {
	c, s := newTestClient()
	defer c.Close()
	var loads atomic.Int64
	var workers sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := "cold"
		c.invalidate(c.namespacedKey(key))
		s.mu.Lock()
		delete(s.data, c.namespacedKey(key))
		delete(s.data, markerKey(c.namespacedKey(key)))
		s.mu.Unlock()
		started, release := make(chan struct{}), make(chan struct{})
		loader := func() (any, error) { loads.Add(1); close(started); <-release; return "value", nil }
		failures := make(chan error, 8)
		workers.Go(func() {
			var dst string
			failures <- c.GetObject(context.Background(), key, &dst, time.Minute, loader)
		})
		<-started
		waiters := make([]*signalingContext, 7)
		for j := range waiters {
			waiters[j] = &signalingContext{Context: context.Background(), entered: make(chan struct{})}
			workers.Add(1)
			go func(ctx *signalingContext) {
				defer workers.Done()
				var dst string
				failures <- c.GetObject(ctx, key, &dst, time.Minute, loader)
			}(waiters[j])
		}
		for _, waiter := range waiters {
			<-waiter.entered
		}
		close(release)
		workers.Wait()
		for range 8 {
			if err := <-failures; err != nil {
				b.Fatal(err)
			}
		}
		waitFill(c, key)
	}
	b.StopTimer()
	s.mu.Lock()
	calls := s.calls
	s.mu.Unlock()
	b.ReportMetric(float64(calls)/float64(b.N), "redis_calls/batch")
	b.ReportMetric(float64(loads.Load())/float64(b.N), "source/batch")
}

type timeoutConn struct{ fakeConn }

func (c timeoutConn) DoContext(ctx context.Context, _ string, _ ...any) (any, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// BenchmarkTimeout measures fallback after the fixed Redis command timeout.
func BenchmarkTimeout(b *testing.B) {
	c, s := newTestClient()
	defer c.Close()
	c.options.getConn = func() redis.Conn { return timeoutConn{fakeConn{s}} }
	var loads atomic.Int64
	loader := func() (any, error) { loads.Add(1); return "value", nil }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("timeout:%d", i)
		var dst string
		if err := c.GetObject(context.Background(), key, &dst, time.Minute, loader); err != nil {
			b.Fatal(err)
		}
		waitFill(c, key)
	}
	b.StopTimer()
	b.ReportMetric(float64(loads.Load())/float64(b.N), "source/op")
}

// BenchmarkL1Parallel measures strict concurrent local reads with metrics enabled.
func BenchmarkL1Parallel(b *testing.B) {
	c, _ := newTestClient()
	defer c.Close()
	c.metric.onMetric = func(string, string, string, int, time.Duration) {}
	value := &benchSample{Name: "sample", Nested: map[string][]string{"value": {strings.Repeat("a", 1024)}}}
	until := time.Now().Add(time.Hour)
	c.mem.set(c.namespacedKey("item"), &entry{value: value, size: 1024, freshUntil: until, serveUntil: until})
	loader := func() (any, error) { panic("unexpected load") }
	strict := AllowStale(false)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			var dst benchSample
			if err := c.GetObject(context.Background(), "item", &dst, time.Hour, loader, strict); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// BenchmarkEncodeRecord measures encoding ordinary nested values for Redis.
func BenchmarkEncodeRecord(b *testing.B) {
	for _, size := range []int{1024, 10240} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			value := benchSample{Name: "sample", Nested: map[string][]string{"value": {strings.Repeat("a", size)}}}
			until := time.UnixMilli(1700000000123)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := encodeRecord(value, until); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
