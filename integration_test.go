//go:build integration

package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
)

var integrationSocket string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "cache-integration-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	integrationSocket = filepath.Join(dir, "redis.sock")
	log, err := os.Create(filepath.Join(dir, "redis.log"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	cmd := exec.Command("redis-server", "--port", "0", "--unixsocket", integrationSocket,
		"--unixsocketperm", "700", "--save", "", "--appendonly", "no", "--dir", dir,
		"--dbfilename", "isolated.rdb")
	cmd.Stdout, cmd.Stderr = log, log
	if err = cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start isolated Redis:", err)
		log.Close()
		os.RemoveAll(dir)
		os.Exit(1)
	}
	ready := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, dialErr := redis.Dial("unix", integrationSocket)
		if dialErr == nil {
			_, dialErr = conn.Do("PING")
			conn.Close()
			if dialErr == nil {
				ready = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	code := 1
	if ready {
		code = m.Run()
	} else {
		fmt.Fprintln(os.Stderr, "isolated Redis did not start")
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	_ = log.Close()
	if !ready {
		if data, readErr := os.ReadFile(filepath.Join(dir, "redis.log")); readErr == nil {
			fmt.Fprintln(os.Stderr, string(data))
		}
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func integrationPool(t *testing.T) *redis.Pool {
	t.Helper()
	socket := integrationSocket
	p := &redis.Pool{MaxIdle: 8, MaxActive: 16, Wait: false, Dial: func() (redis.Conn, error) {
		return redis.Dial("unix", socket, redis.DialReadTimeout(time.Second), redis.DialWriteTimeout(time.Second))
	}}
	t.Cleanup(func() { p.Close() })
	return p
}
func waitSubscribers(t *testing.T, p *redis.Pool, channel string, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn := p.Get()
		v, e := redis.Values(conn.Do("PUBSUB", "NUMSUB", channel))
		conn.Close()
		if e == nil && len(v) == 2 {
			count, _ := redis.Int64(v[1], nil)
			if count >= n {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("subscription did not become ready")
}
func TestRedisDeleteFencesLateLoad(t *testing.T) {
	for _, writeBeforeOld := range []bool{false, true} {
		t.Run(fmt.Sprintf("new-write-first=%v", writeBeforeOld), func(t *testing.T) {
			p := integrationPool(t)
			ns := fmt.Sprintf("integration-%d", time.Now().UnixNano())
			makeClient := func() *client {
				return New(GetConn(p.Get), Namespace(ns), OnError(func(context.Context, error) {})).(*client)
			}
			a, b, third := makeClient(), makeClient(), makeClient()
			defer a.Close()
			defer b.Close()
			defer third.Close()
			waitSubscribers(t, p, a.deleteChannel(), 3)
			started, release := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				var value string
				done <- a.GetObject(context.Background(), "key", &value, time.Minute, func() (any, error) { close(started); <-release; return "old", nil })
			}()
			<-started
			a.mu.Lock()
			oldWork := a.loads[a.namespacedKey("key")]
			a.mu.Unlock()
			if oldWork == nil {
				close(release)
				t.Fatal("missing old load")
			}
			if err := b.Delete(context.Background(), "key"); err != nil {
				close(release)
				t.Fatal(err)
			}
			if writeBeforeOld {
				var fresh string
				if err := b.GetObject(context.Background(), "key", &fresh, time.Minute, func() (any, error) { return "new", nil }); err != nil {
					close(release)
					t.Fatal(err)
				}
				if fresh != "new" {
					t.Fatalf("fresh=%q", fresh)
				}
				waitFill(b, "key")
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			<-oldWork.done
			conn := p.Get()
			raw, err := redis.Bytes(conn.Do("GET", b.namespacedKey("key")))
			conn.Close()
			if !writeBeforeOld {
				if err != redis.ErrNil {
					t.Fatalf("late fill persisted %s: %v", raw, err)
				}
			} else {
				var persisted struct {
					Object string `json:"object"`
				}
				if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted.Object != "new" {
					t.Fatalf("persisted=%s err=%v", raw, err)
				}
			}
			var result string
			var called atomic.Int32
			if err := third.GetObject(context.Background(), "key", &result, time.Minute, func() (any, error) { called.Add(1); return "new", nil }); err != nil {
				t.Fatal(err)
			}
			wantCalls := int32(1)
			if writeBeforeOld {
				wantCalls = 0
			}
			if result != "new" || called.Load() != wantCalls {
				t.Fatalf("result=%q loader=%d want=%d", result, called.Load(), wantCalls)
			}
			waitFill(third, "key")
		})
	}
}
func TestRedisOldWireAndDisabledDelete(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("wire-%d", time.Now().UnixNano())
	enabled := New(GetConn(p.Get), Namespace(ns), OnError(func(context.Context, error) {})).(*client)
	defer enabled.Close()
	disabled := New(GetConn(p.Get), Namespace(ns), Disabled(true), OnError(func(context.Context, error) {})).(*client)
	defer disabled.Close()
	waitSubscribers(t, p, enabled.deleteChannel(), 1)
	// v1 wire fixture, not produced by the candidate encoder.
	body := []byte(fmt.Sprintf(`{"object":{"Name":"old"},"size":0,"expire_at":%d}`, time.Now().Add(time.Minute).UnixMilli()))

	conn := p.Get()
	_, err := conn.Do("SET", enabled.namespacedKey("k"), body, "EX", 240)
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	var value sample
	if err := enabled.GetObject(context.Background(), "k", &value, time.Minute, func() (any, error) { return nil, fmt.Errorf("unexpected load") }); err != nil || value.Name != "old" {
		t.Fatalf("old wire %+v %v", value, err)
	}
	if err := disabled.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for enabled.mem.get(enabled.namespacedKey("k")) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if enabled.mem.get(enabled.namespacedKey("k")) != nil {
		t.Fatal("invalidation not received")
	}
}

func TestRedisResubscribeClearsLocalAndDetachesLoad(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("reconnect-%d", time.Now().UnixNano())
	c := New(GetConn(p.Get), Namespace(ns), OnError(func(context.Context, error) {})).(*client)
	defer c.Close()
	waitSubscribers(t, p, c.deleteChannel(), 1)
	c.mem.set(c.namespacedKey("hot"), &entry{value: "old", size: 3, freshUntil: time.Now().Add(time.Hour), serveUntil: time.Now().Add(time.Hour)})
	started, release := make(chan struct{}), make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		var value string
		returned <- c.GetObject(context.Background(), "work", &value, time.Minute, func() (any, error) { close(started); <-release; return "old", nil })
	}()
	<-started
	c.mu.Lock()
	oldWork := c.loads[c.namespacedKey("work")]
	c.mu.Unlock()
	conn := p.Get()
	_, err := conn.Do("CLIENT", "KILL", "TYPE", "PUBSUB")
	conn.Close()
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for c.mem.get(c.namespacedKey("hot")) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c.mem.get(c.namespacedKey("hot")) != nil {
		close(release)
		t.Fatal("resubscribe did not clear local cache")
	}
	close(release)
	if err := <-returned; err != nil {
		t.Fatal(err)
	}
	<-oldWork.done
	if c.mem.get(c.namespacedKey("work")) != nil {
		t.Fatal("pre-subscription load installed locally")
	}
}

func TestIdleSubscriptionSurvivesPoolReadTimeout(t *testing.T) {
	p := &redis.Pool{MaxIdle: 4, MaxActive: 8, Wait: false, Dial: func() (redis.Conn, error) {
		return redis.Dial("unix", integrationSocket, redis.DialReadTimeout(50*time.Millisecond), redis.DialWriteTimeout(time.Second))
	}}
	defer p.Close()
	c := New(GetConn(p.Get), Namespace(fmt.Sprintf("idle-%d", time.Now().UnixNano())), OnError(func(context.Context, error) {})).(*client)
	defer c.Close()
	waitSubscribers(t, p, c.deleteChannel(), 1)
	key := c.namespacedKey("hot")
	c.mem.set(key, &entry{value: "cached", size: 6, freshUntil: time.Now().Add(time.Minute), serveUntil: time.Now().Add(time.Minute)})
	<-time.After(250 * time.Millisecond)
	if c.mem.get(key) == nil {
		t.Fatal("idle subscription cleared local cache")
	}
	waitSubscribers(t, p, c.deleteChannel(), 1)
}

func TestCloseStopsSubscriptionAndPreservesPool(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("close-%d", time.Now().UnixNano())
	c := New(GetConn(p.Get), Namespace(ns), OnError(func(context.Context, error) {})).(*client)
	waitSubscribers(t, p, c.deleteChannel(), 1)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.watchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("subscription did not exit")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	conn := p.Get()
	reply, err := redis.String(conn.Do("PING"))
	conn.Close()
	if err != nil || reply != "PONG" {
		t.Fatalf("pool ping=%q err=%v", reply, err)
	}
}

func BenchmarkRedisHit(b *testing.B) {
	socket := integrationSocket
	p := &redis.Pool{MaxIdle: 4, MaxActive: 8, Wait: false, Dial: func() (redis.Conn, error) { return redis.Dial("unix", socket) }}
	defer p.Close()
	var reads, loads atomic.Int64
	ns := fmt.Sprintf("bench-%d", time.Now().UnixNano())
	c := New(GetConn(p.Get), Namespace(ns), OnMetric(func(_, _, metric string, _ int, _ time.Duration) {
		if metric == MetricTypeGetRedisHit {
			reads.Add(1)
		}
	}), OnError(func(context.Context, error) {})).(*client)
	defer c.Close()
	loader := func() (any, error) { loads.Add(1); return "value", nil }
	var dst string
	if err := c.GetObject(context.Background(), "k", &dst, time.Minute, loader); err != nil {
		b.Fatal(err)
	}
	waitFill(c, "k")
	reads.Store(0)
	loads.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.mem.clear()
		if err := c.GetObject(context.Background(), "k", &dst, time.Minute, loader); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(reads.Load())/float64(b.N), "redis_get/op")
	b.ReportMetric(float64(loads.Load())/float64(b.N), "source/op")
}

func TestPoolExhaustionWaitModes(t *testing.T) {
	for _, wait := range []bool{false, true} {
		t.Run(fmt.Sprintf("wait=%v", wait), func(t *testing.T) {
			pool := &redis.Pool{MaxActive: 1, MaxIdle: 1, Wait: wait, Dial: func() (redis.Conn, error) { return redis.Dial("unix", integrationSocket) }}
			defer pool.Close()
			held := pool.Get()
			defer held.Close()
			c, _ := newTestClient()
			defer c.Close()
			entered := make(chan struct{})
			var once atomic.Bool
			c.options.GetConn = func() redis.Conn {
				if once.CompareAndSwap(false, true) {
					close(entered)
				}
				return pool.Get()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			var loads atomic.Int32
			go func() {
				var dst string
				result <- c.GetObject(ctx, "pool", &dst, time.Minute, func() (any, error) { loads.Add(1); return "ok", nil })
			}()
			<-entered
			if wait {
				c.mu.Lock()
				work := c.loads[c.namespacedKey("pool")]
				c.mu.Unlock()
				cancel()
				if !errors.Is(<-result, context.Canceled) {
					t.Fatal("waiter did not cancel")
				}
				held.Close()
				<-work.done
				if loads.Load() != 1 {
					t.Fatalf("source calls=%d", loads.Load())
				}
			} else {
				if err := <-result; err != nil {
					t.Fatal(err)
				}
				waitFill(c, "pool")
				if loads.Load() != 1 {
					t.Fatalf("source calls=%d", loads.Load())
				}
			}
		})
	}
}

func TestPublishedLoadExpiryAndFillMarker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		factor int
		strict bool
	}{{"strict_freshness", 4, true}, {"default_retention", 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			p := integrationPool(t)
			c, _ := newTestClient()
			defer c.Close()
			c.options.Namespace = fmt.Sprintf("expired-%s-%d", tc.name, time.Now().UnixNano())
			c.options.RedisTTLFactor = tc.factor
			entered, releaseFill := make(chan struct{}), make(chan struct{})
			var checkouts atomic.Int32
			c.options.GetConn = func() redis.Conn {
				if checkouts.Add(1) == 3 {
					close(entered)
					<-releaseFill
				}
				return p.Get()
			}
			var calls atomic.Int32
			var first string
			if err := c.GetObject(context.Background(), "key", &first, time.Second, func() (any, error) { calls.Add(1); return "old", nil }); err != nil || first != "old" {
				t.Fatalf("first=%q err=%v", first, err)
			}
			<-entered
			c.mu.Lock()
			old := c.loads[c.namespacedKey("key")]
			c.mu.Unlock()
			var joined string
			if err := c.GetObject(context.Background(), "key", &joined, time.Second, func() (any, error) { calls.Add(1); return "unexpected", nil }); err != nil || joined != "old" || calls.Load() != 1 {
				t.Fatalf("joined=%q calls=%d err=%v", joined, calls.Load(), err)
			}
			deadline := old.result.serveUntil
			if tc.strict {
				deadline = old.result.freshUntil
			}
			if d := time.Until(deadline.Add(20 * time.Millisecond)); d > 0 {
				<-time.After(d)
			}
			started, releaseNew := make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			var fresh string
			go func() {
				var opts []Option
				if tc.strict {
					opts = append(opts, GetPolicy(GetPolicyReloadOnExpiry))
				}
				result <- c.GetObject(context.Background(), "key", &fresh, time.Second, func() (any, error) { calls.Add(1); close(started); <-releaseNew; return "new", nil }, opts...)
			}()
			<-started
			c.mu.Lock()
			newer := c.loads[c.namespacedKey("key")]
			c.mu.Unlock()
			if newer == old {
				t.Fatal("expired work reused")
			}
			// The old fill resumes first, after freshness expired, and must not
			// consume the marker held by the new load.
			close(releaseFill)
			<-old.done
			close(releaseNew)
			if err := <-result; err != nil || fresh != "new" {
				t.Fatalf("fresh=%q err=%v", fresh, err)
			}
			<-newer.done
			conn := p.Get()
			raw, err := redis.Bytes(conn.Do("GET", c.namespacedKey("key")))
			conn.Close()
			var persisted struct {
				Object string `json:"object"`
			}
			if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted.Object != "new" {
				t.Fatalf("shared=%s err=%v", raw, err)
			}
			c.mem.clear()
			var cold string
			if err := c.GetObject(context.Background(), "key", &cold, time.Second, func() (any, error) { calls.Add(1); return "unexpected", nil }); err != nil || cold != "new" || calls.Load() != 2 {
				t.Fatalf("cold=%q calls=%d err=%v", cold, calls.Load(), err)
			}
		})
	}
}

func TestRedisConcurrentFillsFirstWriterWins(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("racing-%d", time.Now().UnixNano())
	makeClient := func() *client { c, _ := newTestClient(); c.options.Namespace = ns; c.options.GetConn = p.Get; return c }
	a, b, third := makeClient(), makeClient(), makeClient()
	defer a.Close()
	defer b.Close()
	defer third.Close()
	aStarted, bStarted := make(chan struct{}), make(chan struct{})
	aRelease, bRelease := make(chan struct{}), make(chan struct{})
	aDone, bDone := make(chan error, 1), make(chan error, 1)
	go func() {
		var x string
		aDone <- a.GetObject(context.Background(), "k", &x, time.Minute, func() (any, error) { close(aStarted); <-aRelease; return "late", nil })
	}()
	<-aStarted
	a.mu.Lock()
	aw := a.loads[a.namespacedKey("k")]
	a.mu.Unlock()
	go func() {
		var x string
		bDone <- b.GetObject(context.Background(), "k", &x, time.Minute, func() (any, error) { close(bStarted); <-bRelease; return "winner", nil })
	}()
	<-bStarted
	b.mu.Lock()
	bw := b.loads[b.namespacedKey("k")]
	b.mu.Unlock()
	close(bRelease)
	if err := <-bDone; err != nil {
		t.Fatal(err)
	}
	<-bw.done
	close(aRelease)
	if err := <-aDone; err != nil {
		t.Fatal(err)
	}
	<-aw.done
	if a.mem.get(a.namespacedKey("k")) != nil {
		t.Fatal("loser installed locally")
	}
	conn := p.Get()
	raw, err := redis.Bytes(conn.Do("GET", a.namespacedKey("k")))
	conn.Close()
	var item struct {
		Object string `json:"object"`
	}
	if err != nil || json.Unmarshal(raw, &item) != nil || item.Object != "winner" {
		t.Fatalf("shared=%s err=%v", raw, err)
	}
	var value string
	var calls atomic.Int32
	if err := third.GetObject(context.Background(), "k", &value, time.Minute, func() (any, error) { calls.Add(1); return "unexpected", nil }); err != nil || value != "winner" || calls.Load() != 0 {
		t.Fatalf("value=%q calls=%d err=%v", value, calls.Load(), err)
	}
}

func TestRedisReconnectAfterMissedDeleteZeroTTL(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("missed-%d", time.Now().UnixNano())
	var block atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	c := New(GetConn(func() redis.Conn {
		if block.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return p.Get()
	}), Namespace(ns), OnError(func(context.Context, error) {})).(*client)
	defer c.Close()
	other := New(GetConn(p.Get), Namespace(ns), OnError(func(context.Context, error) {})).(*client)
	defer other.Close()
	waitSubscribers(t, p, c.deleteChannel(), 2)
	var value string
	if err := c.GetObject(context.Background(), "k", &value, 0, func() (any, error) { return "old", nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "k")
	block.Store(true)
	conn := p.Get()
	_, err := conn.Do("CLIENT", "KILL", "TYPE", "PUBSUB")
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	if err := other.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if err := other.GetObject(context.Background(), "k", &value, 0, func() (any, error) { return "new", nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(other, "k")
	close(release)
	waitSubscribers(t, p, c.deleteChannel(), 2)
	deadline := time.Now().Add(5 * time.Second)
	for c.mem.get(c.namespacedKey("k")) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	var calls atomic.Int32
	if err := c.GetObject(context.Background(), "k", &value, 0, func() (any, error) { calls.Add(1); return "unexpected", nil }); err != nil || value != "new" || calls.Load() != 0 {
		t.Fatalf("value=%q calls=%d err=%v", value, calls.Load(), err)
	}
}
