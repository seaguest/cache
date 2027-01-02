package cache

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
)

type benchSample struct {
	Name   string
	Nested map[string][]string
}

// BenchmarkLocal measures cached Get calls.
func BenchmarkLocal(b *testing.B) {
	for _, size := range []int{1024, 10240} {
		b.Run(fmt.Sprintf("json/%d", size), func(b *testing.B) {
			benchmarkLocal(b, benchSample{Name: "sample", Nested: map[string][]string{"value": {strings.Repeat("a", size)}}}, size)
		})
		b.Run(fmt.Sprintf("proto/%d", size), func(b *testing.B) {
			message, _ := structpb.NewStruct(map[string]any{"value": strings.Repeat("a", size)})
			benchmarkLocal(b, message, size)
		})
	}
}

func benchmarkLocal[T any](b *testing.B, value T, size int) {
	c, _ := newTestCache(b)
	defer c.Close()
	c.local.set(c.redisKey("item"), &entry{value: &value, size: size, freshUntil: time.Now().Add(time.Hour), serveUntil: time.Now().Add(time.Hour)})
	loader := func(context.Context) (T, error) { panic("unexpected load") }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Get(context.Background(), "item", time.Hour, loader); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFault measures immediate Redis failure and source fallback.
func BenchmarkFault(b *testing.B) {
	c, s := newTestCache(b)
	defer c.Close()
	s.fail = true
	var loads atomic.Int64
	loader := func(context.Context) (string, error) { loads.Add(1); return "value", nil }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("fault:%d", i)
		if _, err := c.Get(context.Background(), key, time.Minute, loader); err != nil {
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
	c, s := newTestCache(b)
	defer c.Close()
	var loads atomic.Int64
	var workers sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := "cold"
		c.invalidate(c.redisKey(key))
		s.mu.Lock()
		delete(s.data, c.redisKey(key))
		delete(s.data, markerKey(c.redisKey(key)))
		s.mu.Unlock()
		started, release := make(chan struct{}), make(chan struct{})
		loader := func(context.Context) (string, error) { loads.Add(1); close(started); <-release; return "value", nil }
		failures := make(chan error, 8)
		workers.Go(func() {
			_, err := c.Get(context.Background(), key, time.Minute, loader)
			failures <- err
		})
		<-started
		waiters := make([]*signalingContext, 7)
		for j := range waiters {
			waiters[j] = &signalingContext{Context: context.Background(), entered: make(chan struct{})}
			workers.Add(1)
			go func(ctx *signalingContext) {
				defer workers.Done()
				_, err := c.Get(ctx, key, time.Minute, loader)
				failures <- err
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
	c, s := newTestCache(b)
	defer c.Close()
	c.rdb = fakeClient(b, timeoutConn{fakeConn{s}}.DoContext)
	var loads atomic.Int64
	loader := func(context.Context) (string, error) { loads.Add(1); return "value", nil }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("timeout:%d", i)
		if _, err := c.Get(context.Background(), key, time.Minute, loader); err != nil {
			b.Fatal(err)
		}
		waitFill(c, key)
	}
	b.StopTimer()
	b.ReportMetric(float64(loads.Load())/float64(b.N), "source/op")
}

// BenchmarkLocalParallel measures strict concurrent local reads with OnRead set.
func BenchmarkLocalParallel(b *testing.B) {
	c, _ := newTestCache(b)
	defer c.Close()
	c.options.onRead = func(string, Source, bool) {}
	sample := benchSample{Name: "sample", Nested: map[string][]string{"value": {strings.Repeat("a", 1024)}}}
	until := time.Now().Add(time.Hour)
	c.local.set(c.redisKey("item"), &entry{value: &sample, size: 1024, freshUntil: until, serveUntil: until})
	loader := func(context.Context) (benchSample, error) { panic("unexpected load") }
	strict := AllowStale(false)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := c.Get(context.Background(), "item", time.Hour, loader, strict); err != nil {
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
				if _, _, err := encodeRecord(value, until); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
