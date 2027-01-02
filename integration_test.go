//go:build integration

package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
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
		rdb := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket})
		dialErr := rdb.Ping(context.Background()).Err()
		_ = rdb.Close()
		if dialErr == nil {
			ready = true
			break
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

func integrationPool(t *testing.T) *redis.Client {
	t.Helper()
	p := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket, PoolSize: 16, MaxRetries: -1, ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = p.Close() })
	return p
}
func waitSubscribers(t *testing.T, p *redis.Client, channel string, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		counts, err := p.PubSubNumSub(context.Background(), channel).Result()
		if err == nil && counts[channel] >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("subscription did not become ready")
}

// waitWatching waits until c has processed its subscription confirmation, which
// clears local state. PUBSUB NUMSUB can report the subscriber before that.
func waitWatching(t *testing.T, p *redis.Client, c *Cache) {
	t.Helper()
	key := c.redisKey("watching")
	until := time.Now().Add(time.Minute)
	c.local.set(key, &entry{value: new("v"), freshUntil: until, serveUntil: until})
	if err := p.Publish(context.Background(), c.deleteChannel(), key).Err(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for c.local.get(key) != nil {
		if time.Now().After(deadline) {
			t.Fatal("invalidation not received")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRedisDeleteFencesLateLoad(t *testing.T) {
	for _, writeBeforeOld := range []bool{false, true} {
		t.Run(fmt.Sprintf("new-write-first=%v", writeBeforeOld), func(t *testing.T) {
			p := integrationPool(t)
			ns := fmt.Sprintf("integration-%d", time.Now().UnixNano())
			makeClient := func() *Cache {
				return New(p, 64<<20, Namespace(ns), OnError(func(error) {}))
			}
			a, b, third := makeClient(), makeClient(), makeClient()
			defer a.Close()
			defer b.Close()
			defer third.Close()
			waitSubscribers(t, p, a.deleteChannel(), 3)
			waitWatching(t, p, a)
			waitWatching(t, p, b)
			waitWatching(t, p, third)
			started, release := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := a.Get(context.Background(), "key", time.Minute, blocked("old", started, release))
				done <- err
			}()
			<-started
			a.mu.Lock()
			oldFlight := a.flights[a.redisKey("key")]
			a.mu.Unlock()
			if oldFlight == nil {
				close(release)
				t.Fatal("missing old load")
			}
			if err := b.Delete(context.Background(), "key"); err != nil {
				close(release)
				t.Fatal(err)
			}
			if writeBeforeOld {
				fresh, err := b.Get(context.Background(), "key", time.Minute, value("new"))
				if err != nil {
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
			<-oldFlight.done
			raw, err := p.Get(context.Background(), b.redisKey("key")).Bytes()
			if !writeBeforeOld {
				if err != redis.Nil {
					t.Fatalf("late fill persisted %s: %v", raw, err)
				}
			} else {
				var persisted struct {
					Value string `json:"value"`
				}
				if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted.Value != "new" {
					t.Fatalf("persisted=%s err=%v", raw, err)
				}
			}
			var called atomic.Int32
			result, err := third.Get(context.Background(), "key", time.Minute, func(context.Context) (string, error) { called.Add(1); return "new", nil })
			if err != nil {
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
func TestRedisDisabledDelete(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("wire-%d", time.Now().UnixNano())
	enabled := New(p, 64<<20, Namespace(ns), OnError(func(error) {}))
	defer enabled.Close()
	disabled := New(p, 64<<20, Namespace(ns), Disabled(true), OnError(func(error) {}))
	defer disabled.Close()
	waitSubscribers(t, p, enabled.deleteChannel(), 1)
	waitWatching(t, p, enabled)
	got, err := enabled.Get(context.Background(), "k", time.Minute, value(sample{Name: "cached"}))
	if err != nil || got.Name != "cached" {
		t.Fatalf("value %+v %v", got, err)
	}
	waitFill(enabled, "k")
	if err := disabled.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for enabled.local.get(enabled.redisKey("k")) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if enabled.local.get(enabled.redisKey("k")) != nil {
		t.Fatal("invalidation not received")
	}
}

func TestRedisResubscribeClearsLocalAndDetachesLoad(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("reconnect-%d", time.Now().UnixNano())
	c := New(p, 64<<20, Namespace(ns), OnError(func(error) {}))
	defer c.Close()
	waitSubscribers(t, p, c.deleteChannel(), 1)
	waitWatching(t, p, c)
	c.local.set(c.redisKey("hot"), &entry{value: new("old"), size: 3, freshUntil: time.Now().Add(time.Hour), serveUntil: time.Now().Add(time.Hour)})
	started, release := make(chan struct{}), make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), "key", time.Minute, blocked("old", started, release))
		returned <- err
	}()
	<-started
	c.mu.Lock()
	oldFlight := c.flights[c.redisKey("key")]
	c.mu.Unlock()
	_, err := p.Do(context.Background(), "CLIENT", "KILL", "TYPE", "PUBSUB").Result()
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for c.local.get(c.redisKey("hot")) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c.local.get(c.redisKey("hot")) != nil {
		close(release)
		t.Fatal("resubscribe did not clear local cache")
	}
	close(release)
	if err := <-returned; err != nil {
		t.Fatal(err)
	}
	<-oldFlight.done
	if c.local.get(c.redisKey("key")) != nil {
		t.Fatal("pre-subscription load installed locally")
	}
}

func TestIdleSubscriptionSurvivesPoolReadTimeout(t *testing.T) {
	p := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket, ReadTimeout: 50 * time.Millisecond, WriteTimeout: time.Second})
	defer p.Close()
	c := New(p, 64<<20, Namespace(fmt.Sprintf("idle-%d", time.Now().UnixNano())), OnError(func(error) {}))
	defer c.Close()
	waitSubscribers(t, p, c.deleteChannel(), 1)
	waitWatching(t, p, c)
	key := c.redisKey("hot")
	c.local.set(key, &entry{value: new("cached"), size: 6, freshUntil: time.Now().Add(time.Minute), serveUntil: time.Now().Add(time.Minute)})
	<-time.After(250 * time.Millisecond)
	if c.local.get(key) == nil {
		t.Fatal("idle subscription cleared local cache")
	}
	waitSubscribers(t, p, c.deleteChannel(), 1)
}

// watcherRunning reports whether a watchInvalidations goroutine that New started
// on the calling goroutine still exists.
func watcherRunning() bool {
	buf := make([]byte, 1<<20)
	self := strings.Fields(string(buf[:runtime.Stack(buf, false)]))[1]
	creator := "created by github.com/seaguest/cache.New in goroutine " + self + "\n"
	for stack := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(stack, ".(*Cache).watchInvalidations(") && strings.Contains(stack, creator) {
			return true
		}
	}
	return false
}

func TestCloseStopsSubscriptionAndPreservesPool(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("close-%d", time.Now().UnixNano())
	c := New(p, 64<<20, Namespace(ns), OnError(func(error) {}))
	waitSubscribers(t, p, c.deleteChannel(), 1)
	// Other tests' watchers were not started by this goroutine.
	if !watcherRunning() {
		t.Fatal("watcher goroutine not found")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for exit := time.Now().Add(2 * time.Second); watcherRunning(); time.Sleep(time.Millisecond) {
		if time.Now().After(exit) {
			t.Fatal("watcher goroutine did not exit")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		counts, err := p.PubSubNumSub(context.Background(), c.deleteChannel()).Result()
		if err != nil {
			t.Fatal(err)
		}
		if counts[c.deleteChannel()] == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("subscription did not exit")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	reply, err := p.Ping(context.Background()).Result()
	if err != nil || reply != "PONG" {
		t.Fatalf("pool ping=%q err=%v", reply, err)
	}
}

func BenchmarkRedisHit(b *testing.B) {
	p := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket, PoolSize: 8})
	defer p.Close()
	var reads, loads atomic.Int64
	ns := fmt.Sprintf("bench-%d", time.Now().UnixNano())
	c := New(p, 64<<20, Namespace(ns), OnRead(func(_ string, source Source, _ bool) {
		if source == SourceRedis {
			reads.Add(1)
		}
	}), OnError(func(error) {}))
	defer c.Close()
	loader := func(context.Context) (string, error) { loads.Add(1); return "value", nil }
	if _, err := c.Get(context.Background(), "k", time.Minute, loader); err != nil {
		b.Fatal(err)
	}
	waitFill(c, "k")
	reads.Store(0)
	loads.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.local.clear()
		if _, err := c.Get(context.Background(), "k", time.Minute, loader); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(reads.Load())/float64(b.N), "redis_get/op")
	b.ReportMetric(float64(loads.Load())/float64(b.N), "source/op")
}

func TestPublishedLoadExpiryAndFillMarker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		factor int
		strict bool
	}{{"strict_freshness", 4, true}, {"default_retention", 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			p := integrationPool(t)
			c, _ := newTestCache(t)
			defer c.Close()
			c.options.namespace = fmt.Sprintf("expired-%s-%d", tc.name, time.Now().UnixNano())
			c.options.redisTTLFactor = tc.factor
			entered, releaseFill := make(chan struct{}), make(chan struct{})
			var checkouts atomic.Int32
			c.rdb = p.WithTimeout(redisTimeout)
			c.rdb.AddHook(blockFillHook{entered: entered, release: releaseFill, count: &checkouts})
			var calls atomic.Int32
			counted := func(v string) func(context.Context) (string, error) {
				return func(context.Context) (string, error) { calls.Add(1); return v, nil }
			}
			if first, err := c.Get(context.Background(), "key", time.Second, counted("old")); err != nil || first != "old" {
				t.Fatalf("first=%q err=%v", first, err)
			}
			<-entered
			c.mu.Lock()
			old := c.flights[c.redisKey("key")]
			c.mu.Unlock()
			if joined, err := c.Get(context.Background(), "key", time.Second, counted("unexpected")); err != nil || joined != "old" || calls.Load() != 1 {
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
				v, err := c.Get(context.Background(), "key", time.Second, func(context.Context) (string, error) {
					calls.Add(1)
					close(started)
					<-releaseNew
					return "new", nil
				}, AllowStale(!tc.strict))
				fresh = v
				result <- err
			}()
			<-started
			c.mu.Lock()
			newer := c.flights[c.redisKey("key")]
			c.mu.Unlock()
			if newer == old {
				t.Fatal("expired flight reused")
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
			raw, err := p.Get(context.Background(), c.redisKey("key")).Bytes()
			var persisted struct {
				Value string `json:"value"`
			}
			if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted.Value != "new" {
				t.Fatalf("shared=%s err=%v", raw, err)
			}
			c.local.clear()
			if cold, err := c.Get(context.Background(), "key", time.Second, counted("unexpected")); err != nil || cold != "new" || calls.Load() != 2 {
				t.Fatalf("cold=%q calls=%d err=%v", cold, calls.Load(), err)
			}
		})
	}
}

func TestRedisConcurrentFillsFirstWriterWins(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("racing-%d", time.Now().UnixNano())
	makeClient := func() *Cache {
		c, _ := newTestCache(t)
		c.options.namespace = ns
		c.rdb = p.WithTimeout(redisTimeout)
		return c
	}
	a, b, third := makeClient(), makeClient(), makeClient()
	defer a.Close()
	defer b.Close()
	defer third.Close()
	aStarted, bStarted := make(chan struct{}), make(chan struct{})
	aRelease, bRelease := make(chan struct{}), make(chan struct{})
	aDone, bDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := a.Get(context.Background(), "k", time.Minute, blocked("late", aStarted, aRelease))
		aDone <- err
	}()
	<-aStarted
	a.mu.Lock()
	af := a.flights[a.redisKey("k")]
	a.mu.Unlock()
	go func() {
		_, err := b.Get(context.Background(), "k", time.Minute, blocked("winner", bStarted, bRelease))
		bDone <- err
	}()
	<-bStarted
	b.mu.Lock()
	bf := b.flights[b.redisKey("k")]
	b.mu.Unlock()
	close(bRelease)
	if err := <-bDone; err != nil {
		t.Fatal(err)
	}
	<-bf.done
	close(aRelease)
	if err := <-aDone; err != nil {
		t.Fatal(err)
	}
	<-af.done
	if a.local.get(a.redisKey("k")) != nil {
		t.Fatal("loser installed locally")
	}
	raw, err := p.Get(context.Background(), a.redisKey("k")).Bytes()
	var item struct {
		Value string `json:"value"`
	}
	if err != nil || json.Unmarshal(raw, &item) != nil || item.Value != "winner" {
		t.Fatalf("shared=%s err=%v", raw, err)
	}
	var calls atomic.Int32
	value, err := third.Get(context.Background(), "k", time.Minute, func(context.Context) (string, error) { calls.Add(1); return "unexpected", nil })
	if err != nil || value != "winner" || calls.Load() != 0 {
		t.Fatalf("value=%q calls=%d err=%v", value, calls.Load(), err)
	}
}

type blockFillHook struct {
	entered chan struct{}
	release chan struct{}
	count   *atomic.Int32
}

func (h blockFillHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h blockFillHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h blockFillHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		// The first fill attempt by hash. A NOSCRIPT retry follows the release.
		if cmd.Name() == "evalsha" && cmd.Args()[1] == fillScript.Hash() && h.count.Add(1) == 1 {
			close(h.entered)
			<-h.release
		}
		return next(ctx, cmd)
	}
}

// A Redis that lost its script cache is sent the source again.
func TestRedisScriptFlushFallsBack(t *testing.T) {
	p := integrationPool(t)
	c := New(p, 64<<20, Namespace(fmt.Sprintf("flush-%d", time.Now().UnixNano())), OnError(func(err error) { t.Error(err) }))
	defer c.Close()
	// A late subscribe confirmation would detach the load that is waited for.
	waitSubscribers(t, p, c.deleteChannel(), 1)
	waitWatching(t, p, c)
	for _, key := range []string{"before", "after"} {
		if err := p.ScriptFlush(context.Background()).Err(); err != nil {
			t.Fatal(err)
		}
		if v, err := c.Get(context.Background(), key, time.Minute, value(key)); err != nil || v != key {
			t.Fatalf("value=%q err=%v", v, err)
		}
		waitFill(c, key)
		c.local.clear()
		if v, err := c.Get(context.Background(), key, time.Minute, unexpected[string]); err != nil || v != key {
			t.Fatalf("shared value=%q err=%v", v, err)
		}
	}
}

// A record that is stale or corrupt is claimed by the second script call, so
// the loaded value can replace it.
func TestRedisRefreshRewritesStaleAndCorruptRecords(t *testing.T) {
	p := integrationPool(t)
	c := New(p, 64<<20, Namespace(fmt.Sprintf("refresh-%d", time.Now().UnixNano())), OnError(func(error) {}))
	defer c.Close()
	waitSubscribers(t, p, c.deleteChannel(), 1)
	waitWatching(t, p, c)
	for key, record := range map[string]string{"stale": `{"value":"old","fresh_until":1}`, "corrupt": `corrupt`} {
		if err := p.Set(context.Background(), c.redisKey(key), record, time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		var loads atomic.Int32
		got, err := c.Get(context.Background(), key, time.Minute, func(context.Context) (string, error) { loads.Add(1); return "new", nil }, AllowStale(false))
		if err != nil || got != "new" || loads.Load() != 1 {
			t.Fatalf("%s: value=%q loads=%d err=%v", key, got, loads.Load(), err)
		}
		waitFill(c, key)
		raw, err := p.Get(context.Background(), c.redisKey(key)).Bytes()
		var persisted struct {
			Value string `json:"value"`
		}
		if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted.Value != "new" {
			t.Fatalf("%s: shared=%s err=%v", key, raw, err)
		}
	}
}

func TestPoolExhaustionFallsBack(t *testing.T) {
	p := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket, PoolSize: 1, MaxActiveConns: 1, PoolTimeout: time.Second, ContextTimeoutEnabled: true, MaxRetries: -1})
	defer p.Close()
	var reports, loads atomic.Int32
	c := New(p, 64<<20, OnError(func(error) { reports.Add(1) }))
	defer c.Close()
	waitSubscribers(t, p, c.deleteChannel(), 1)
	waitWatching(t, p, c)
	held := p.Conn()
	defer held.Close()
	if err := held.Ping(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	value, err := c.Get(context.Background(), "exhausted", time.Minute, func(context.Context) (string, error) { loads.Add(1); return "fallback", nil })
	elapsed := time.Since(start)
	if err != nil || value != "fallback" || elapsed < 70*time.Millisecond || elapsed > 500*time.Millisecond || reports.Load() != 1 || loads.Load() != 1 {
		t.Fatalf("value=%q err=%v elapsed=%v reports=%d loads=%d", value, err, elapsed, reports.Load(), loads.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx, "cancelled", time.Minute, func(context.Context) (string, error) { return "late", nil })
		result <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter cancel: %v", err)
	}
}

func TestRedisReconnectAfterMissedDeleteZeroTTL(t *testing.T) {
	p := integrationPool(t)
	ns := fmt.Sprintf("missed-%d", time.Now().UnixNano())
	var block atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	rdb := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket, MaxRetries: -1,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if block.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	})
	defer rdb.Close()
	c := New(rdb, 64<<20, Namespace(ns), OnError(func(error) {}))
	defer c.Close()
	other := New(p, 64<<20, Namespace(ns), OnError(func(error) {}))
	defer other.Close()
	waitSubscribers(t, p, c.deleteChannel(), 2)
	waitWatching(t, p, c)
	waitWatching(t, p, other)
	if _, err := c.Get(context.Background(), "k", 0, value("old")); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "k")
	block.Store(true)
	if err := p.Do(context.Background(), "CLIENT", "KILL", "TYPE", "PUBSUB").Err(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("reconnect did not start")
	}
	if err := other.Delete(context.Background(), "k"); err != nil {
		close(release)
		t.Fatal(err)
	}
	if _, err := other.Get(context.Background(), "k", 0, value("new")); err != nil {
		close(release)
		t.Fatal(err)
	}
	waitFill(other, "k")
	close(release)
	waitSubscribers(t, p, c.deleteChannel(), 2)
	deadline := time.Now().Add(5 * time.Second)
	for c.local.get(c.redisKey("k")) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	var calls atomic.Int32
	if value, err := c.Get(context.Background(), "k", 0, func(context.Context) (string, error) { calls.Add(1); return "unexpected", nil }); err != nil || value != "new" || calls.Load() != 0 {
		t.Fatalf("value=%q calls=%d err=%v", value, calls.Load(), err)
	}
}

type countingHook struct{ calls *atomic.Int32 }

func (h countingHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h countingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h countingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "evalsha" {
			h.calls.Add(1)
		}
		return next(ctx, cmd)
	}
}
func TestClientHookAndTimeoutOwnership(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			p := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket, ContextTimeoutEnabled: enabled, ReadTimeout: 40 * time.Millisecond, WriteTimeout: 60 * time.Millisecond, MaxRetries: -1})
			defer p.Close()
			var calls atomic.Int32
			p.AddHook(countingHook{calls: &calls})
			c := New(p, 64<<20, Namespace(fmt.Sprintf("hook-%v-%d", enabled, time.Now().UnixNano())), OnError(func(error) {}))
			defer c.Close()
			waitSubscribers(t, p, c.deleteChannel(), 1)
			waitWatching(t, p, c)
			if !enabled && (c.rdb.Options().ReadTimeout != 40*time.Millisecond || c.rdb.Options().WriteTimeout != 40*time.Millisecond) {
				t.Fatalf("clone timeouts read=%v write=%v", c.rdb.Options().ReadTimeout, c.rdb.Options().WriteTimeout)
			}
			if _, err := c.Get(context.Background(), "k", time.Minute, value("v")); err != nil {
				t.Fatal(err)
			}
			waitFill(c, "k")
			if calls.Load() == 0 {
				t.Fatalf("enabled=%v hook calls=%d", enabled, calls.Load())
			}
		})
	}
}

func TestCancelDeleteWaitingForPool(t *testing.T) {
	for _, mode := range []string{"close", "caller", "close-default", "caller-default"} {
		t.Run(mode, func(t *testing.T) {
			p := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket, PoolSize: 1, MaxActiveConns: 1, ContextTimeoutEnabled: !strings.HasSuffix(mode, "-default"), MaxRetries: -1})
			defer p.Close()
			c := New(p, 64<<20, Namespace(fmt.Sprintf("wait-%d", time.Now().UnixNano())), OnError(func(error) {}))
			defer c.Close()
			waitSubscribers(t, p, c.deleteChannel(), 1)
			waitWatching(t, p, c)
			key := c.redisKey("k")
			if err := p.Set(context.Background(), key, "preserved", time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
			held := p.Conn()
			if err := held.Ping(context.Background()).Err(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- c.Delete(ctx, "k") }()
			deadline := time.Now().Add(time.Second)
			for p.PoolStats().PendingRequests == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if p.PoolStats().PendingRequests == 0 {
				held.Close()
				t.Fatal("delete did not wait for pool")
			}
			if strings.HasPrefix(mode, "close") {
				c.Close()
			} else {
				cancel()
			}
			err := <-result
			held.Close()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("delete after cancellation: %v", err)
			}
			value, err := p.Get(context.Background(), key).Result()
			if err != nil || value != "preserved" {
				t.Fatalf("value=%q err=%v", value, err)
			}
		})
	}
}
