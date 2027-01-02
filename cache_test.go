package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/big"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/structpb"
)

type fakeValue struct {
	data    []byte
	expires time.Time
}
type fakeStore struct {
	mu          sync.Mutex
	data        map[string]fakeValue
	fail        bool
	failSet     bool
	failPublish bool
	calls       int
	reads       int
	fills       int
}
type fakeConn struct{ s *fakeStore }
type fakeHook struct {
	fn func(context.Context, string, ...any) (any, error)
}

func (h fakeHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h fakeHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h fakeHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		value, err := h.fn(ctx, strings.ToUpper(args[0].(string)), args[1:]...)
		switch c := cmd.(type) {
		case *redis.Cmd:
			c.SetVal(value)
		case *redis.StatusCmd:
			if value != nil {
				c.SetVal(value.(string))
			}
		case *redis.IntCmd:
			if value != nil {
				c.SetVal(value.(int64))
			}
		}
		cmd.SetErr(err)
		return err
	}
}
func fakeClient(tb testing.TB, fn func(context.Context, string, ...any) (any, error)) *redis.Client {
	r := redis.NewClient(&redis.Options{Addr: "unused", ContextTimeoutEnabled: true})
	tb.Cleanup(func() { _ = r.Close() })
	r.AddHook(fakeHook{fn: fn})
	return r
}
func (c fakeConn) DoContext(ctx context.Context, cmd string, args ...any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.fail {
		return nil, errors.New("redis unavailable")
	}
	get := func(key string) (any, int64) {
		v, ok := s.data[key]
		if !ok {
			return nil, -2
		}
		if v.expires.IsZero() {
			return string(v.data), -1
		}
		d := time.Until(v.expires)
		if d <= 0 {
			delete(s.data, key)
			return nil, -2
		}
		return string(v.data), d.Milliseconds()
	}
	switch cmd {
	case "PING":
		return "PONG", nil
	case "DEL":
		var n int64
		for _, x := range args {
			k := x.(string)
			if _, ok := s.data[k]; ok {
				n++
				delete(s.data, k)
			}
		}
		return n, nil
	case "PUBLISH":
		if s.failPublish {
			return nil, errors.New("publish unavailable")
		}
		return int64(1), nil
	case "EVALSHA":
		switch args[0].(string) {
		case claimScript.Hash():
			key, mk := args[2].(string), args[3].(string)
			id, force := args[4].(string), args[6].(bool)
			if !force {
				s.reads++
			}
			data, ttl := get(key)
			var marker any
			if data == nil || force {
				if v, _ := get(mk); v == nil {
					s.data[mk] = fakeValue{data: []byte(id), expires: time.Now().Add(time.Hour)}
				}
				marker, _ = get(mk)
			}
			return []any{marker, data, ttl}, nil
		case fillScript.Hash():
			if s.failSet {
				return nil, errors.New("write unavailable")
			}
			key, mk := args[2].(string), args[3].(string)
			v, _ := get(mk)
			if v == nil || v.(string) != args[4].(string) {
				return int64(0), nil
			}
			ttl := args[6].(int64)
			freshUntil := args[7].(int64)
			if !time.Now().Before(time.UnixMilli(freshUntil)) {
				return int64(0), nil
			}
			delete(s.data, mk)
			item := fakeValue{data: append([]byte(nil), args[5].([]byte)...)}
			if ttl > 0 {
				item.expires = time.UnixMilli(ttl)
			}
			s.data[key] = item
			s.fills++
			return int64(1), nil
		}
	}
	return nil, fmt.Errorf("unsupported %s", cmd)
}
func newTestCache(tb testing.TB) (*Cache, *fakeStore) {
	s := &fakeStore{data: map[string]fakeValue{}}
	ctx, cancel := context.WithCancel(context.Background())
	opts := options{namespace: "test", redisTTLFactor: 4, loadTimeout: 10 * time.Second, onError: func(error) {}}
	c := &Cache{ctx: ctx, cancel: cancel, rdb: fakeClient(tb, fakeConn{s}.DoContext), options: opts, local: newLRU(64 << 20), flights: map[string]*flight{}}
	return c, s
}

// newPeer returns another client that shares store.
func newPeer(tb testing.TB, store *fakeStore) *Cache {
	c, _ := newTestCache(tb)
	c.rdb = fakeClient(tb, fakeConn{store}.DoContext)
	return c
}
func waitFill(c *Cache, key string) {
	if f := inFlight(c, key); f != nil {
		<-f.done
	}
}

type sample struct {
	Name   string
	Values map[string][]int
}

func TestReadThroughAndIsolation(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	var loads atomic.Int32
	loader := func(context.Context) (*sample, error) {
		loads.Add(1)
		return &sample{Name: "first", Values: map[string][]int{"a": {1, 2}}}, nil
	}
	first := mustGet(t, c, "key", loader)
	first.Values["a"][0] = 9
	second := mustGet(t, c, "key", loader)
	if second.Values["a"][0] != 1 || loads.Load() != 1 {
		t.Fatalf("second=%+v loads=%d", second, loads.Load())
	}
	c.local.clear()
	third := mustGet(t, c, "key", loader)
	if !reflect.DeepEqual(second, third) || loads.Load() != 1 {
		t.Fatalf("L2=%+v loads=%d", third, loads.Load())
	}
}
func TestDeleteFencesLateLoad(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), "key", time.Minute, blocked("old", started, release))
		done <- err
	}()
	<-started
	if err := c.Delete(context.Background(), "key"); err != nil {
		t.Fatal(err)
	}
	mustGet(t, c, "key", value("new"))
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c.local.clear()
	if result := mustGet(t, c, "key", value("unexpected")); result != "new" {
		t.Fatalf("got %q", result)
	}
}
func TestFailureUsesLocal(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	s.fail = true
	mustGet(t, c, "k", value("ok"))
	mustGet(t, c, "k", unexpected[string])
}
func TestProtoIsolation(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	p, _ := structpb.NewStruct(map[string]any{"nested": map[string]any{"n": "original"}})
	first := mustGet(t, c, "proto", value(p))
	first.Fields["nested"].GetStructValue().Fields["n"] = structpb.NewStringValue("changed")
	second := mustGet(t, c, "proto", unexpected[*structpb.Struct])
	if got := second.Fields["nested"].GetStructValue().Fields["n"].GetStringValue(); got != "original" {
		t.Fatal(got)
	}
	c.local.clear()
	third := mustGet(t, c, "proto", unexpected[*structpb.Struct])
	if third.GetFields()["nested"].GetStructValue().Fields["n"].GetStringValue() != "original" {
		t.Fatal(third)
	}
}

func (c fakeConn) ReceiveContext(context.Context) (any, error) { return nil, nil }

func TestStaleWaiterRespectsDeadlineAndErrorPrecedence(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	old := staleEntry("old")
	f := newFlight(reflect.TypeFor[string]())
	f.offerStale(old, SourceLocal)
	f.finish(nil, SourceLocal, errors.New("source down"))
	if got, err := c.wait(context.Background(), f, true); err != nil || got != (served{old, SourceLocal, true}) {
		t.Fatalf("usable stale = %v, %v", got, err)
	}
	old.serveUntil = time.Now().Add(-time.Second)
	if _, err := c.wait(context.Background(), f, true); err == nil || err.Error() != "source down" {
		t.Fatalf("expired stale error %v", err)
	}
	old.serveUntil = time.Now().Add(time.Minute)
	until := time.Now().Add(time.Minute)
	f.result, f.source, f.err = &entry{value: new("new"), freshUntil: until, serveUntil: until}, SourceLoader, nil
	if got, err := c.wait(context.Background(), f, true); err != nil || got != (served{f.result, SourceLoader, false}) {
		t.Fatalf("fresh result = %v, %v", got, err)
	}
}

func TestFillDeadlineIncludesConnectionWait(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	key := c.redisKey("deadline")
	s.data[markerKey(key)] = fakeValue{data: []byte("id"), expires: time.Now().Add(time.Hour)}
	entered, release := make(chan struct{}), make(chan struct{})
	c.rdb = fakeClient(t, func(ctx context.Context, cmd string, args ...any) (any, error) {
		close(entered)
		<-release
		return fakeConn{s}.DoContext(ctx, cmd, args...)
	})
	deadline := time.Now().Add(50 * time.Millisecond)
	result := make(chan error, 1)
	go func() {
		_, err := c.storeRedis(key, "id", []byte(`{"value":"old","fresh_until":1}`), deadline, deadline)
		result <- err
	}()
	<-entered
	<-time.After(time.Until(deadline) + time.Millisecond)
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	_, stored := s.data[key]
	_, marker := s.data[markerKey(key)]
	s.mu.Unlock()
	if stored || !marker {
		t.Fatalf("expired fill stored=%v marker retained=%v", stored, marker)
	}
}
func TestDeleteCanceledOrClosedDoesNotAcquire(t *testing.T) {
	c, _ := newTestCache(t)
	var gets atomic.Int32
	c.rdb = fakeClient(t, func(context.Context, string, ...any) (any, error) { gets.Add(1); return nil, errors.New("unexpected") })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(c.Delete(ctx, "x"), context.Canceled) {
		t.Fatal("expected canceled")
	}
	c.Close()
	if !errors.Is(c.Delete(context.Background(), "x"), ErrClosed) {
		t.Fatal("expected closed")
	}
	if _, err := c.Get(context.Background(), "x", time.Minute, unexpected[string]); !errors.Is(err, ErrClosed) {
		t.Fatal("expected closed", err)
	}
	if gets.Load() != 0 {
		t.Fatalf("acquired %d times", gets.Load())
	}
}

func TestProtoExplicitNullPointerOnRedis(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	load := value(structpb.NewNullValue())
	mustGet(t, c, "nullptrproto", load)
	c.local.clear()
	second := mustGet(t, c, "nullptrproto", load)
	if second == nil {
		t.Fatal("explicit null message became nil pointer")
	}
	if _, ok := second.Kind.(*structpb.Value_NullValue); !ok {
		t.Fatalf("expected explicit null, got %v", second)
	}
}
func TestNilProtoPointerIsDistinctFromExplicitNull(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	var nilMessage *structpb.Value
	for i := range 3 {
		if i == 2 {
			c.local.clear()
		}
		if got := mustGet(t, c, "nilproto", value(nilMessage)); got != nil {
			t.Fatalf("path %d: got %v", i, got)
		}
	}
	s.mu.Lock()
	raw := append([]byte(nil), s.data[c.redisKey("nilproto")].data...)
	s.mu.Unlock()
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	if item["nil"] != true {
		t.Fatalf("no nil discriminator: %s", raw)
	}
}
func TestOrdinaryNilUsesDiscriminator(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	var empty []string
	mustGet(t, c, "nil-list", value(empty))
	s.mu.Lock()
	raw := append([]byte(nil), s.data[c.redisKey("nil-list")].data...)
	s.mu.Unlock()
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	if item["nil"] != true {
		t.Fatalf("missing nil discriminator: %s", raw)
	}
}

func TestMixedPoliciesShareRefresh(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	s.data[c.redisKey("mixed")] = staleRecord("old")
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	loader := func(context.Context) (string, error) { calls.Add(1); close(started); <-release; return "new", nil }
	strict := make(chan string, 1)
	failure := make(chan error, 1)
	go func() {
		v, err := c.Get(context.Background(), "mixed", time.Minute, loader, AllowStale(false))
		strict <- v
		failure <- err
	}()
	<-started
	if stale, err := c.Get(context.Background(), "mixed", time.Minute, loader); err != nil || stale != "old" {
		close(release)
		t.Fatalf("stale=%q err=%v", stale, err)
	}
	close(release)
	fresh := <-strict
	if err := <-failure; err != nil || fresh != "new" || calls.Load() != 1 {
		t.Fatalf("fresh=%q calls=%d err=%v", fresh, calls.Load(), err)
	}
}
func TestCloseDetachesBlockedLoader(t *testing.T) {
	c, _ := newTestCache(t)
	started, release, canceled := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	returned := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), "k", time.Minute, func(ctx context.Context) (string, error) {
			close(started)
			<-ctx.Done()
			canceled <- ctx.Err()
			<-release
			return "late", nil
		})
		returned <- err
	}()
	<-started
	f := inFlight(c, "k")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(<-returned, ErrClosed) {
		t.Fatal("waiter was not closed")
	}
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatal("Close did not cancel the loader", err)
	}
	close(release)
	<-f.done
	if c.local.get(c.redisKey("k")) != nil {
		t.Fatal("closed client installed late value")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidRecordAndTypeMismatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    []byte
		replace bool
	}{
		{"malformed", []byte("not-json"), true},
		{"missing-value", []byte(`{"fresh_until":0}`), true},
		{"invalid-nil", []byte(`{"value":42,"fresh_until":0,"nil":true}`), true},
		{"malformed-expiry", []byte(`{"value":42,"fresh_until":"broken"}`), true},
		{"incompatible", []byte(fmt.Sprintf(`{"value":{"Name":"other"},"fresh_until":%d}`, time.Now().Add(time.Minute).UnixMilli())), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := newTestCache(t)
			defer c.Close()
			key := c.redisKey("key")
			s.data[key] = fakeValue{data: tc.body, expires: time.Now().Add(time.Minute)}
			if got := mustGet(t, c, "key", value(42)); got != 42 {
				t.Fatalf("value=%d", got)
			}
			s.mu.Lock()
			body := append([]byte(nil), s.data[key].data...)
			s.mu.Unlock()
			if tc.replace == reflect.DeepEqual(body, tc.body) {
				t.Fatalf("replace=%v body=%s", tc.replace, body)
			}
		})
	}
}

func TestDisabledCanceledWaitDoesNotWriteLater(t *testing.T) {
	var gets atomic.Int32
	rdb := fakeClient(t, func(context.Context, string, ...any) (any, error) { gets.Add(1); return nil, errors.New("unexpected") })
	c := New(rdb, 1<<20, Disabled(true))
	defer c.Close()
	start, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	var got string
	go func() {
		v, err := c.Get(ctx, "key", time.Second, blocked("late", start, release))
		got = v
		result <- err
	}()
	<-start
	cancel()
	if !errors.Is(<-result, context.Canceled) {
		t.Fatal("expected canceled")
	}
	close(release)
	if got != "" || gets.Load() != 0 || len(c.LocalStats().Entries) != 0 {
		t.Fatalf("got=%q gets=%d", got, gets.Load())
	}
}

func TestEntryDeadlineBoundaries(t *testing.T) {
	now := time.Unix(100, 0)
	e := &entry{freshUntil: now, serveUntil: now.Add(time.Second)}
	if !e.fresh(now.Add(-time.Nanosecond)) || e.fresh(now) || e.fresh(now.Add(time.Nanosecond)) {
		t.Fatal("fresh boundary")
	}
	if !e.usable(now) || e.usable(now.Add(time.Second)) {
		t.Fatal("serve boundary")
	}
	e.serveUntil = now
	if e.usable(now) {
		t.Fatal("equal deadline must expire")
	}
}
func TestDecodeDeadlineAndZeroTTL(t *testing.T) {
	now := time.Now()
	raw := []byte(fmt.Sprintf(`{"value":"v","fresh_until":%d}`, now.Add(time.Minute).UnixMilli()))
	e, err := decodeEntry[string](raw, 1000, now)
	if err != nil {
		t.Fatal(err)
	}
	if !e.serveUntil.Equal(now.Add(time.Second)) || e.freshUntil.After(e.serveUntil) {
		t.Fatalf("fresh=%v serve=%v", e.freshUntil, e.serveUntil)
	}
	zero := []byte(`{"value":"v","fresh_until":0}`)
	e, err = decodeEntry[string](zero, -1, now)
	if err != nil || !e.freshUntil.Equal(now.Add(time.Minute)) || !e.serveUntil.Equal(e.freshUntil) {
		t.Fatalf("zero=%+v err=%v", e, err)
	}
}
func TestOversizedReplacementRemovesOldEntry(t *testing.T) {
	l := newLRU(1000)
	until := time.Now().Add(time.Hour)
	add := func(key, v string, size int) {
		l.set(key, &entry{value: v, size: size, freshUntil: until, serveUntil: until})
	}
	add("same", "old", 1)
	add("other", "keep", 1)
	add("same", "huge", 1000)
	if l.get("same") != nil || l.get("other") == nil {
		t.Fatal("oversized replacement retained old or evicted another key")
	}
}

func TestOneClientMultipleTypesAndTenants(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	first := mustGet(t, c, "tenant-a:profile", value("Ada"))
	second := mustGet(t, c, "tenant-b:balance", value(42))
	if first != "Ada" || second != 42 {
		t.Fatalf("first=%q second=%d", first, second)
	}
}
func TestSnapshotDoesNotRetainLoaderObject(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	source := &sample{Name: "first", Values: map[string][]int{"x": {1}}}
	mustGet(t, c, "k", value(source))
	source.Values["x"][0] = 9
	if again := mustGet(t, c, "k", unexpected[*sample]); again.Values["x"][0] != 1 {
		t.Fatal("cache retained source object")
	}
}

func TestMixedPoliciesDefaultFirst(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	s.data[c.redisKey("mixed-default")] = staleRecord("old")
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	loader := func(context.Context) (string, error) { calls.Add(1); close(started); <-release; return "new", nil }
	if stale, err := c.Get(context.Background(), "mixed-default", time.Minute, loader); err != nil || stale != "old" {
		t.Fatalf("stale=%q err=%v", stale, err)
	}
	<-started
	strict := make(chan string, 1)
	failure := make(chan error, 1)
	waitCtx := &signalingContext{Context: context.Background(), entered: make(chan struct{})}
	go func() {
		v, err := c.Get(waitCtx, "mixed-default", time.Minute, loader, AllowStale(false))
		strict <- v
		failure <- err
	}()
	<-waitCtx.entered
	close(release)
	fresh := <-strict
	if err := <-failure; err != nil || fresh != "new" || calls.Load() != 1 {
		t.Fatalf("fresh=%q calls=%d err=%v", fresh, calls.Load(), err)
	}
}

type signalingContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *signalingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestRedisFailureAndWriteFailureRemainAvailable(t *testing.T) {
	t.Run("read-failure", func(t *testing.T) {
		c, s := newTestCache(t)
		defer c.Close()
		s.fail = true
		var reports atomic.Int32
		c.options.onError = func(error) { reports.Add(1) }
		if got := mustGet(t, c, "k", value("value")); got != "value" {
			t.Fatal(got)
		}
		s.mu.Lock()
		calls := s.calls
		s.mu.Unlock()
		if calls != 1 || reports.Load() != 1 {
			t.Fatalf("redis calls=%d reports=%d", calls, reports.Load())
		}
		if c.local.get(c.redisKey("k")) == nil {
			t.Fatal("successful source was not installed locally")
		}
	})
	t.Run("write-failure", func(t *testing.T) {
		c, s := newTestCache(t)
		defer c.Close()
		s.failSet = true
		var reports atomic.Int32
		c.options.onError = func(error) { reports.Add(1) }
		if got := mustGet(t, c, "k", value("value")); got != "value" {
			t.Fatal(got)
		}
		if reports.Load() != 1 || c.local.get(c.redisKey("k")) == nil {
			t.Fatalf("reports=%d local=%v", reports.Load(), c.local.get(c.redisKey("k")))
		}
	})
}

func TestOutageRepeatedFreshnessWindows(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	s.fail = true
	var count atomic.Int32
	load := func(context.Context) (int, error) { return int(count.Add(1)), nil }
	mustGet(t, c, "outage", load)
	for range 3 {
		e := c.local.get(c.redisKey("outage"))
		if e == nil {
			t.Fatal("missing local entry")
		}
		e.freshUntil = time.Now().Add(-time.Second)
		mustGet(t, c, "outage", load)
		for range 50 {
			mustGet(t, c, "outage", load)
		}
	}
	if count.Load() != 4 {
		t.Fatalf("source calls=%d, want one initial plus three refreshes", count.Load())
	}
}
func TestLoaderPanicEndsFlightAndNextReadRecovers(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	_, err := c.Get(context.Background(), "k", time.Minute, func(context.Context) (string, error) { panic("broken") })
	if err == nil {
		t.Fatal("panic should become an error")
	}
	waitFill(c, "k")
	if got := mustGet(t, c, "k", value("recovered")); got != "recovered" {
		t.Fatalf("got=%q", got)
	}
}

type customValue struct{ Value string }

func (v *customValue) DeepCopy() any { return &customValue{Value: v.Value} }
func TestCustomCopyAndEncodingFailure(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	source := &customValue{Value: "original"}
	mustGet(t, c, "custom", value(source))
	source.Value = "mutated"
	if hit := mustGet(t, c, "custom", unexpected[*customValue]); hit.Value != "original" {
		t.Fatalf("hit=%+v", hit)
	}
	mustGet(t, c, "by-value", value(customValue{Value: "original"}))
	if hit := mustGet(t, c, "by-value", unexpected[customValue]); hit.Value != "original" {
		t.Fatalf("hit=%+v", hit)
	}
	type holder struct{ Function func() }
	if got, err := c.Get(context.Background(), "bad", time.Minute, value(holder{Function: func() {}})); err == nil || got.Function != nil {
		t.Fatal("encoding failure succeeded")
	}
}

func TestLocalStaleRefreshesFromFreshRedis(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	key := c.redisKey("item")
	c.local.set(key, staleEntry("old"))
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"value":"new","fresh_until":%d}`, time.Now().Add(time.Minute).UnixMilli())), expires: time.Now().Add(4 * time.Minute)}
	var calls atomic.Int32
	load := func(context.Context) (string, error) { calls.Add(1); return "unexpected", nil }
	mustGet(t, c, "item", load)
	if got := mustGet(t, c, "item", load); got != "new" || calls.Load() != 0 {
		t.Fatalf("value=%q calls=%d", got, calls.Load())
	}
}
func TestZeroTTLRechecksRedisAndFactorOne(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	var loads atomic.Int32
	load := func(context.Context) (string, error) { loads.Add(1); return "value", nil }
	if _, err := c.Get(context.Background(), "permanent", 0, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "permanent")
	e := c.local.get(c.redisKey("permanent"))
	e.freshUntil = time.Now().Add(-time.Second)
	e.serveUntil = e.freshUntil
	s.mu.Lock()
	before := s.reads
	s.mu.Unlock()
	if _, err := c.Get(context.Background(), "permanent", 0, load); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	after := s.reads
	s.mu.Unlock()
	if after != before+1 || loads.Load() != 1 {
		t.Fatalf("redis reads=%d source calls=%d", after-before, loads.Load())
	}
	c.options.redisTTLFactor = 1
	mustGet(t, c, "factor-one", load)
	e = c.local.get(c.redisKey("factor-one"))
	if e.freshUntil.After(e.serveUntil) || e.serveUntil.Sub(e.freshUntil) > time.Millisecond {
		t.Fatalf("fresh=%v serve=%v", e.freshUntil, e.serveUntil)
	}
}

func TestDeleteFailurePreservesResultBoundary(t *testing.T) {
	for _, publishFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("publish=%v", publishFailure), func(t *testing.T) {
			c, s := newTestCache(t)
			defer c.Close()
			key := c.redisKey("k")
			s.data[key] = fakeValue{data: []byte("old")}
			until := time.Now().Add(time.Hour)
			c.local.set(key, &entry{value: new("old"), size: 3, freshUntil: until, serveUntil: until})
			s.fail = !publishFailure
			s.failPublish = publishFailure
			c.options.onError = func(err error) { t.Error("returned error also reported:", err) }
			if err := c.Delete(context.Background(), "k"); err == nil {
				t.Fatal("expected error")
			}
			if c.local.get(key) != nil {
				t.Fatal("local value remained")
			}
			s.mu.Lock()
			_, exists := s.data[key]
			s.mu.Unlock()
			if exists == publishFailure {
				t.Fatalf("publishFailure=%v sharedExists=%v", publishFailure, exists)
			}
		})
	}
}
func TestCloseWhileConnectionAcquisitionBlocked(t *testing.T) {
	c, s := newTestCache(t)
	entered, release := make(chan struct{}), make(chan struct{})
	c.rdb = fakeClient(t, func(ctx context.Context, cmd string, args ...any) (any, error) {
		close(entered)
		<-release
		return fakeConn{s}.DoContext(ctx, cmd, args...)
	})
	result := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), "k", time.Minute, func(context.Context) (string, error) {
			t.Error("loader started after close")
			return "late", nil
		})
		result <- err
	}()
	<-entered
	f := inFlight(c, "k")
	c.Close()
	if !errors.Is(<-result, ErrClosed) {
		t.Fatal("waiter did not close")
	}
	close(release)
	<-f.done
	s.mu.Lock()
	calls := s.calls
	s.mu.Unlock()
	if calls != 0 {
		t.Fatalf("redis calls after close: %d", calls)
	}
}

func TestConcurrentWaitersHaveIndependentSnapshots(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	started, release := make(chan struct{}), make(chan struct{})
	source := &sample{Name: "original", Values: map[string][]int{"n": {1}}}
	var calls atomic.Int32
	load := func(context.Context) (*sample, error) { calls.Add(1); close(started); <-release; return source, nil }
	results := make(chan *sample, 2)
	errs := make(chan error, 2)
	run := func(ctx context.Context) {
		v, err := c.Get(ctx, "k", time.Minute, load)
		results <- v
		errs <- err
	}
	go run(context.Background())
	<-started
	ctx := &signalingContext{Context: context.Background(), entered: make(chan struct{})}
	go run(ctx)
	<-ctx.entered
	close(release)
	first, second := <-results, <-results
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	first.Values["n"][0] = 7
	if first == second || second.Values["n"][0] != 1 || calls.Load() != 1 {
		t.Fatalf("first=%p second=%p value=%v calls=%d", first, second, second.Values, calls.Load())
	}
	waitFill(c, "k")
	source.Values["n"][0] = 8
	if hit := mustGet(t, c, "k", load); hit.Values["n"][0] != 1 {
		t.Fatalf("hit=%+v", hit)
	}
}

type cyclicValue struct{ Next *cyclicValue }

func TestCyclicSourceReturnsEncodingError(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	source := &cyclicValue{}
	source.Next = source
	if got, err := c.Get(context.Background(), "cycle", time.Minute, value(source)); err == nil || got != nil {
		t.Fatalf("error=%v value=%p", err, got)
	}
}

func TestFillMarkerLongLoadAndExpiry(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			c, s := newTestCache(t)
			defer c.Close()
			started, release := make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			go func() {
				_, err := c.Get(context.Background(), "slow", time.Hour, blocked("value", started, release))
				result <- err
			}()
			<-started
			f := inFlight(c, "slow")
			marker := markerKey(c.redisKey("slow"))
			s.mu.Lock()
			v, ok := s.data[marker]
			if !ok || time.Until(v.expires) < 59*time.Minute {
				s.mu.Unlock()
				close(release)
				t.Fatal("marker does not permit long loads")
			}
			if expired {
				v.expires = time.Now().Add(-time.Second)
			} else {
				v.expires = v.expires.Add(-45 * time.Second)
			}
			s.data[marker] = v
			s.mu.Unlock()
			close(release)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			<-f.done
			s.mu.Lock()
			_, stored := s.data[c.redisKey("slow")]
			s.mu.Unlock()
			local := c.local.get(c.redisKey("slow")) != nil
			if stored == expired || local == expired {
				t.Fatalf("expired=%v shared=%v local=%v", expired, stored, local)
			}
		})
	}
}

func TestLocalLRUCapacityAndReload(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	c.local.maxBytes = 1000
	fresh, expired := time.Now().Add(time.Hour), time.Now().Add(-time.Second)
	put := func(k string, freshUntil time.Time) {
		c.local.set(c.redisKey(k), &entry{value: &k, size: 200, freshUntil: freshUntil, serveUntil: fresh})
	}
	put("a", fresh)
	put("b", fresh)
	if c.local.get(c.redisKey("a")) == nil {
		t.Fatal("a absent")
	}
	put("c", expired)
	if c.local.get(c.redisKey("b")) != nil || c.local.get(c.redisKey("a")) == nil || c.local.get(c.redisKey("c")) == nil {
		t.Fatal("wrong eviction")
	}
	cost := int64(len("test:a") + 200 + entryOverhead)
	want := LocalStats{Entries: []LocalEntry{{"c", cost}, {"a", cost}}, EvictedFresh: 1}
	if got := c.LocalStats(); !reflect.DeepEqual(got, want) {
		t.Fatalf("stats=%+v", got)
	}
	// Evicting an entry that is no longer fresh is not counted.
	c.local.get(c.redisKey("a"))
	put("d", fresh)
	if got := c.LocalStats(); got.EvictedFresh != 1 || c.local.get(c.redisKey("c")) != nil {
		t.Fatalf("stats=%+v", got)
	}
	c.local.get(c.redisKey("a")).serveUntil = expired
	if got := c.LocalStats(); len(got.Entries) != 1 || got.Entries[0].Key != "d" {
		t.Fatalf("unusable entry listed: %+v", got)
	}
	var count atomic.Int32
	load := func(context.Context) (string, error) { count.Add(1); return "reloaded", nil }
	if got := mustGet(t, c, "b", load); got != "reloaded" || count.Load() != 1 {
		t.Fatalf("got=%q loads=%d", got, count.Load())
	}
	if mustGet(t, c, "b", load); count.Load() != 1 {
		t.Fatalf("second loads=%d", count.Load())
	}
}

func TestFirstWaiterCancellationKeepsSharedLoad(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	started, release := make(chan struct{}), make(chan struct{})
	type tag struct{}
	var calls atomic.Int32
	load := func(ctx context.Context) (string, error) {
		calls.Add(1)
		close(started)
		<-release
		if err := ctx.Err(); err != nil || ctx.Value(tag{}) != "trace" {
			return "", fmt.Errorf("loader context: err=%v value=%v", err, ctx.Value(tag{}))
		}
		return "value", nil
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), tag{}, "trace"))
	first := make(chan error, 1)
	go func() { _, err := c.Get(ctx, "key", time.Minute, load); first <- err }()
	<-started
	waitCtx := &signalingContext{Context: context.Background(), entered: make(chan struct{})}
	second := make(chan error, 1)
	var got string
	go func() {
		v, err := c.Get(waitCtx, "key", time.Minute, load)
		got = v
		second <- err
	}()
	<-waitCtx.entered
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	if err := <-second; err != nil || got != "value" || calls.Load() != 1 {
		t.Fatalf("value=%q calls=%d err=%v", got, calls.Load(), err)
	}
}

func TestCompletedFailedLoadIsNotReused(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	old := newFlight(reflect.TypeFor[string]())
	old.finish(nil, SourceLocal, errors.New("previous failure"))
	c.mu.Lock()
	c.flights[c.redisKey("k")] = old
	c.mu.Unlock()
	var calls atomic.Int32
	got := mustGet(t, c, "k", func(context.Context) (string, error) { calls.Add(1); return "recovered", nil })
	if got != "recovered" || calls.Load() != 1 {
		t.Fatalf("value=%q calls=%d", got, calls.Load())
	}
}

func TestEncodeRecordRoundTrip(t *testing.T) {
	value := map[string][]string{"special": {"<&\u2028>"}, "empty": {}}
	until := time.UnixMilli(1700000000123)
	body, _, err := encodeRecord(value, until)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := decodeEntry[map[string][]string](body, int64(time.Hour/time.Millisecond), until.Add(-time.Minute))
	if err != nil || !reflect.DeepEqual(*entry.value.(*map[string][]string), value) || !entry.freshUntil.Equal(until) {
		t.Fatalf("entry=%+v err=%v", entry, err)
	}
}

func TestDeleteSeparateBudgetsAndCallerDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline time.Duration
		wantErr  bool
	}{
		{"separate", 0, false}, {"caller_deadline", 110 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestCache(t)
			defer c.Close()
			var calls atomic.Int32
			c.rdb = fakeClient(t, func(ctx context.Context, cmd string, args ...any) (any, error) {
				if cmd == "PING" {
					return "PONG", nil
				}
				calls.Add(1)
				timer := time.NewTimer(70 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
					return int64(1), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			ctx := context.Background()
			if tc.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.deadline)
				defer cancel()
			}
			err := c.Delete(ctx, "key")
			if (err != nil) != tc.wantErr || calls.Load() != 2 {
				t.Fatalf("err=%v calls=%d", err, calls.Load())
			}
		})
	}
}

type privateValue struct {
	Name  string
	list  []int
	index map[string]int
}

type dashValue struct {
	Name   string
	Hidden []int `json:"-"`
}

type anyValue struct{ Small, Large any }

type protoHolder struct{ V structpb.Value }

type pointerMarshaler struct{ n int }

func (p *pointerMarshaler) MarshalJSON() ([]byte, error) { return json.Marshal(fmt.Sprint(p.n)) }
func (p *pointerMarshaler) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	var err error
	p.n, err = strconv.Atoi(text)
	return err
}

type collectionsValue struct {
	NilList, EmptyList []int
	NilMap, EmptyMap   map[string]int
}

// checkReadPaths compares the first read, the local hit, a second client's Redis
// hit and that client's local hit with want.
func checkReadPaths[T any](t *testing.T, load func() T, view func(*T) any, want any) {
	t.Helper()
	writer, store := newTestCache(t)
	defer writer.Close()
	reader := newPeer(t, store)
	defer reader.Close()
	var loads atomic.Int32
	loader := func(context.Context) (T, error) { loads.Add(1); return load(), nil }
	for i, c := range []*Cache{writer, writer, reader, reader} {
		got := mustGet(t, c, "key", loader)
		if got := view(&got); !reflect.DeepEqual(got, want) {
			t.Errorf("read %d: got %#v, want %#v", i, got, want)
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if loads.Load() != 1 || store.reads != 2 {
		t.Errorf("loads=%d redis reads=%d", loads.Load(), store.reads)
	}
}

func whole[T any](v *T) any { return *v }

func TestEveryReadPathReturnsSameContent(t *testing.T) {
	const digits = "123456789012345678901234567890"
	number := func() *big.Int {
		n, _ := new(big.Int).SetString(digits, 10)
		return n
	}
	t.Run("big-int", func(t *testing.T) {
		checkReadPaths(t, func() big.Int { return *number() }, func(v *big.Int) any { return v.String() }, digits)
	})
	t.Run("big-int-pointer", func(t *testing.T) {
		checkReadPaths(t, number, func(v **big.Int) any { return (*v).String() }, digits)
	})
	t.Run("netip", func(t *testing.T) {
		checkReadPaths(t, func() netip.Addr { return netip.MustParseAddr("10.1.2.3") }, whole[netip.Addr], netip.AddrFrom4([4]byte{10, 1, 2, 3}))
	})
	t.Run("private-slice-and-map", func(t *testing.T) {
		checkReadPaths(t, func() privateValue { return privateValue{"n", []int{1}, map[string]int{"a": 1}} }, whole[privateValue], privateValue{Name: "n"})
	})
	t.Run("json-dash", func(t *testing.T) {
		checkReadPaths(t, func() dashValue { return dashValue{"n", []int{1}} }, whole[dashValue], dashValue{Name: "n"})
	})
	t.Run("int-in-any", func(t *testing.T) {
		checkReadPaths(t, func() anyValue { return anyValue{7, int64(1<<53 + 1)} }, whole[anyValue], anyValue{float64(7), float64(1 << 53)})
	})
	t.Run("nested-proto-by-value", func(t *testing.T) {
		load := func() *protoHolder {
			holder := &protoHolder{}
			holder.V.Kind = &structpb.Value_NumberValue{NumberValue: 2}
			return holder
		}
		checkReadPaths(t, load, func(v **protoHolder) any { return (*v).V.GetNumberValue() }, float64(2))
	})
	t.Run("pointer-receiver-marshaler", func(t *testing.T) {
		checkReadPaths(t, func() pointerMarshaler { return pointerMarshaler{3} }, whole[pointerMarshaler], pointerMarshaler{3})
	})
	t.Run("time-with-zone", func(t *testing.T) {
		load := func() time.Time {
			return time.Date(2027, 1, 2, 3, 4, 5, 6, time.FixedZone("named", 5*3600+45*60))
		}
		view := func(v *time.Time) any {
			zone, _ := v.Zone()
			return []string{v.Format(time.RFC3339Nano), zone}
		}
		checkReadPaths(t, load, view, []string{"2027-01-02T03:04:05.000000006+05:45", ""})
	})
	t.Run("nil-and-empty", func(t *testing.T) {
		checkReadPaths(t, func() collectionsValue {
			return collectionsValue{EmptyList: []int{}, EmptyMap: map[string]int{}}
		}, whole[collectionsValue], collectionsValue{nil, []int{}, nil, map[string]int{}})
	})
}

func TestUndecodableValueIsNotStored(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	// An interface field encodes, but JSON cannot decode into it.
	type holder struct{ Value fmt.Stringer }
	var loads int
	loader := func(context.Context) (*holder, error) { loads++; return &holder{Value: time.Minute}, nil }
	for range 2 {
		got, err := c.Get(context.Background(), "key", time.Minute, loader)
		var typeError *json.UnmarshalTypeError
		if !errors.As(err, &typeError) || got != nil {
			t.Fatalf("got=%v err=%v", got, err)
		}
		waitFill(c, "key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, stored := s.data[c.redisKey("key")]
	if stored || s.fills != 0 || c.local.get(c.redisKey("key")) != nil || loads != 2 {
		t.Fatalf("stored=%v fills=%d loads=%d", stored, s.fills, loads)
	}
}

func TestMutationDuringReadsAndDeletes(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	ctx := context.Background()
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 50 {
				var source *sample
				got, err := c.Get(ctx, "key", time.Minute, func(context.Context) (*sample, error) {
					source = &sample{Name: "original", Values: map[string][]int{"n": {1}}}
					return source, nil
				})
				if err != nil || got.Name != "original" || !reflect.DeepEqual(got.Values, map[string][]int{"n": {1}}) {
					t.Errorf("got=%+v err=%v", got, err)
					return
				}
				got.Values["n"][0] = 2
				if source != nil {
					source.Values["n"][0] = 3
				}
			}
		})
	}
	workers.Go(func() {
		for range 50 {
			if err := c.Delete(ctx, "key"); err != nil {
				t.Error(err)
				return
			}
		}
	})
	workers.Wait()
}

func inFlight(c *Cache, key string) *flight {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flights[c.redisKey(key)]
}

// value returns a loader of v.
func value[T any](v T) func(context.Context) (T, error) {
	return func(context.Context) (T, error) { return v, nil }
}

func unexpected[T any](context.Context) (T, error) {
	var zero T
	return zero, errors.New("unexpected load")
}

// blocked returns a loader of v that signals started and waits for release.
func blocked[T any](v T, started, release chan struct{}) func(context.Context) (T, error) {
	return func(context.Context) (T, error) { close(started); <-release; return v, nil }
}

// mustGet reads key and waits for the fill.
func mustGet[T any](t testing.TB, c *Cache, key string, load func(context.Context) (T, error), opts ...GetOption) T {
	t.Helper()
	v, err := c.Get(context.Background(), key, time.Minute, load, opts...)
	if err != nil {
		t.Fatal(err)
	}
	waitFill(c, key)
	return v
}

func staleRecord(value string) fakeValue {
	return fakeValue{data: []byte(fmt.Sprintf(`{"value":%q,"fresh_until":%d}`, value, time.Now().Add(-time.Second).UnixMilli())), expires: time.Now().Add(time.Minute)}
}

func staleEntry(value string) *entry {
	return &entry{value: &value, size: len(value), freshUntil: time.Now().Add(-time.Second), serveUntil: time.Now().Add(time.Minute)}
}

func TestCanceledWaiterGetsNothing(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	start, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	type outcome struct {
		value sample
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		v, err := c.Get(ctx, "key", time.Minute, blocked(sample{Name: "late"}, start, release))
		result <- outcome{v, err}
	}()
	<-start
	cancel()
	if got := <-result; !errors.Is(got.err, context.Canceled) || got.value.Name != "" {
		t.Fatalf("got=%+v", got)
	}
	close(release)
	waitFill(c, "key")
}

func TestNilSliceOnEveryPath(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	var empty []string
	for i := range 3 {
		if i == 2 {
			c.local.clear()
		}
		if got := mustGet(t, c, "nil", value(empty)); got != nil {
			t.Fatalf("%d: %#v", i, got)
		}
	}
}

func TestInvalidTTLAndLoader(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	for _, ttl := range []time.Duration{-time.Second, time.Millisecond} {
		if _, err := c.Get(context.Background(), "k", ttl, value("value")); !errors.Is(err, ErrInvalidTTL) {
			t.Fatal(ttl)
		}
	}
	var missing func(context.Context) (string, error)
	if _, err := c.Get(context.Background(), "k", time.Second, missing); err == nil {
		t.Fatal("expected loader error")
	}
}

func TestZeroLocalLimitStoresNothing(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	c.local.maxBytes = 0
	mustGet(t, c, "k", value("v"))
	if got := mustGet(t, c, "k", unexpected[string]); got != "v" || s.reads != 2 || len(c.LocalStats().Entries) != 0 {
		t.Fatalf("got=%q reads=%d", got, s.reads)
	}
}

func TestBackgroundRefreshSurvivesCallerCancel(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	c.local.set(c.redisKey("k"), staleEntry("old"))
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	got, err := c.Get(ctx, "k", time.Minute, func(ctx context.Context) (string, error) {
		<-release
		return "new", ctx.Err()
	})
	if err != nil || got != "old" {
		t.Fatalf("got=%q err=%v", got, err)
	}
	cancel()
	f := inFlight(c, "k")
	close(release)
	<-f.done
	if got := mustGet(t, c, "k", unexpected[string]); got != "new" {
		t.Fatalf("got=%q", got)
	}
}

func TestLoadTimeout(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	c.options.loadTimeout = 10 * time.Millisecond
	_, err := c.Get(context.Background(), "k", time.Minute, func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Error("zero LoadTimeout accepted")
		}
	}()
	New(c.rdb, 0, LoadTimeout(0))
}

func TestDisabledReturnsSameContentAsEnabled(t *testing.T) {
	type mixed struct {
		Hidden string `json:"-"`
		Number any
	}
	c, s := newTestCache(t)
	defer c.Close()
	disabled := New(c.rdb, 1<<20, Disabled(true))
	defer disabled.Close()
	var loads int
	load := func(context.Context) (*mixed, error) { loads++; return &mixed{"secret", 7}, nil }
	want := mustGet(t, c, "enabled", load)
	calls := s.calls
	for range 2 {
		got := mustGet(t, disabled, "disabled", load)
		if !reflect.DeepEqual(got, want) || got.Hidden != "" || got.Number != float64(7) {
			t.Fatalf("disabled=%+v enabled=%+v", got, want)
		}
	}
	if loads != 3 || s.calls != calls {
		t.Fatalf("loads=%d redis calls=%d", loads, s.calls-calls)
	}
}

func TestWrongTypeReadDoesNotBreakRightType(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	mustGet(t, c, "k", value("text"))
	if _, err := c.Get(context.Background(), "k", time.Minute, unexpected[int]); err == nil {
		t.Fatal("string read as int")
	}
	waitFill(c, "k")
	if got := mustGet(t, c, "k", unexpected[string]); got != "text" {
		t.Fatalf("got=%q", got)
	}

	// A load in flight for another type is replaced, not joined.
	started, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		got, err := c.Get(context.Background(), "flight", time.Minute, blocked("text", started, release))
		if err == nil && got != "text" {
			err = errors.New(got)
		}
		first <- err
	}()
	<-started
	if got := mustGet(t, c, "flight", value(42)); got != 42 {
		t.Fatalf("got=%d", got)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

func TestOnReadSourceAndStale(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	var reads []string
	c.options.onRead = func(key string, source Source, stale bool) {
		reads = append(reads, fmt.Sprintf("%s %s %v", key, source, stale))
	}
	mustGet(t, c, "k", value("v"))
	mustGet(t, c, "k", unexpected[string])
	c.local.clear()
	mustGet(t, c, "k", unexpected[string])
	c.local.set(c.redisKey("local"), staleEntry("old"))
	s.mu.Lock()
	s.data[c.redisKey("redis")] = staleRecord("old")
	s.mu.Unlock()
	// The refresh stays blocked so the read cannot observe its result.
	for _, key := range []string{"local", "redis"} {
		release := make(chan struct{})
		if _, err := c.Get(context.Background(), key, time.Minute, blocked("new", make(chan struct{}), release)); err != nil {
			t.Fatal(err)
		}
		close(release)
		waitFill(c, key)
	}
	if _, err := c.Get(context.Background(), "failed", time.Minute, unexpected[string]); err == nil {
		t.Fatal("expected error")
	}
	want := []string{"k loader false", "k local false", "k redis false", "local local true", "redis redis true"}
	if !reflect.DeepEqual(reads, want) {
		t.Fatalf("reads=%q", reads)
	}
}

func TestLoaderErrorReportedOnlyWithStaleValue(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	reports := make(chan error, 4)
	c.options.onError = func(err error) { reports <- err }
	down := errors.New("source down")
	load := func(context.Context) (string, error) { return "", down }
	if _, err := c.Get(context.Background(), "cold", time.Minute, load); !errors.Is(err, down) {
		t.Fatal(err)
	}
	waitFill(c, "cold")
	if len(reports) != 0 {
		t.Fatal("returned error also reported:", <-reports)
	}
	c.local.set(c.redisKey("k"), staleEntry("old"))
	if got := mustGet(t, c, "k", load); got != "old" {
		t.Fatalf("got=%q", got)
	}
	if err := <-reports; !errors.Is(err, down) {
		t.Fatal(err)
	}
}

// A script is one Redis round trip.
func TestRedisRoundTrips(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	key := c.redisKey("k")
	// get reads "k" past the local tier and returns the commands it cost,
	// including the fill. A stale read returns before its refresh, whose loader
	// is held until then so that the stale value is the one returned.
	get := func(want string) int {
		t.Helper()
		c.local.clear()
		s.mu.Lock()
		before := s.calls
		s.mu.Unlock()
		release := make(chan struct{})
		if want != "old" {
			close(release)
		}
		got, err := c.Get(context.Background(), "k", time.Minute, func(context.Context) (string, error) {
			<-release
			return "loaded", nil
		})
		if err != nil || got != want {
			t.Fatalf("got=%q want=%q err=%v", got, want, err)
		}
		if want == "old" {
			close(release)
		}
		waitFill(c, "k")
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.calls - before
	}
	put := func(record string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.data[key] = fakeValue{data: []byte(record), expires: time.Now().Add(time.Minute)}
	}
	if n := get("loaded"); n != 2 {
		t.Errorf("miss: round trips=%d, want claim and fill", n)
	}
	if n := get("loaded"); n != 1 {
		t.Errorf("fresh hit: round trips=%d, want one", n)
	}
	// The stale value is returned while the refresh is still running.
	put(`{"value":"old","fresh_until":1}`)
	if n := get("old"); n != 3 {
		t.Errorf("stale refresh: round trips=%d, want read, claim and fill", n)
	}
	put(`corrupt`)
	if n := get("loaded"); n != 3 {
		t.Errorf("corrupt record: round trips=%d, want read, claim and fill", n)
	}
}

// Waiters get a stale Redis value without waiting for the claim that follows.
func TestStaleRedisValueIsOfferedBeforeSecondClaim(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	s.data[c.redisKey("k")] = staleRecord("old")
	entered, release := make(chan struct{}), make(chan struct{})
	c.rdb = fakeClient(t, func(ctx context.Context, cmd string, args ...any) (any, error) {
		if args[0] == claimScript.Hash() && args[6] == true {
			close(entered)
			<-release
		}
		return fakeConn{s}.DoContext(ctx, cmd, args...)
	})
	result := make(chan string, 1)
	go func() {
		got, err := c.Get(context.Background(), "k", time.Minute, value("new"))
		result <- fmt.Sprint(got, " ", err)
	}()
	defer func() {
		close(release)
		waitFill(c, "k")
	}()
	select {
	case got := <-result:
		if got != "old <nil>" {
			t.Fatalf("got=%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale value waited for the second claim")
	}
	<-entered
}

// Close cancels cache-owned work, which is not a failure to report.
func TestCloseReportsNothing(t *testing.T) {
	countReports := func(t *testing.T, c *Cache) *atomic.Int32 {
		reports := new(atomic.Int32)
		c.options.onError = func(err error) { reports.Add(1); t.Log(err) }
		return reports
	}
	// closeAndWait closes c while the load of "k" is blocked and fails the test
	// if that load reported anything.
	closeAndWait := func(t *testing.T, c *Cache, entered <-chan struct{}, reports *atomic.Int32) {
		t.Helper()
		<-entered
		f := inFlight(c, "k")
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		<-f.done
		if reports.Load() != 0 {
			t.Fatalf("reports=%d", reports.Load())
		}
	}
	t.Run("redis_command", func(t *testing.T) {
		c, _ := newTestCache(t)
		entered := make(chan struct{})
		c.rdb = fakeClient(t, func(ctx context.Context, _ string, _ ...any) (any, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		reports := countReports(t, c)
		result := make(chan error, 1)
		go func() {
			_, err := c.Get(context.Background(), "k", time.Minute, unexpected[string])
			result <- err
		}()
		closeAndWait(t, c, entered, reports)
		if err := <-result; !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
	})
	t.Run("loader_behind_stale_value", func(t *testing.T) {
		c, _ := newTestCache(t)
		c.local.set(c.redisKey("k"), staleEntry("old"))
		entered := make(chan struct{})
		reports := countReports(t, c)
		got, err := c.Get(context.Background(), "k", time.Minute, func(ctx context.Context) (string, error) {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		})
		if err != nil || got != "old" {
			t.Fatalf("got=%q err=%v", got, err)
		}
		closeAndWait(t, c, entered, reports)
	})
}

func TestDefaultLoggerIncludesError(t *testing.T) {
	// SetDefault also redirects the log package, so restore both.
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	defer func() {
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
	}()
	var out bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	c, _ := newTestCache(t)
	defer c.Close()
	c.options.onError = nil
	c.report("read Redis", errors.New("redis unavailable"))
	if !strings.Contains(out.String(), `error="redis unavailable"`) {
		t.Fatalf("log=%q", out.String())
	}
}

// Records are shared with other versions during a rollout.
func TestRedisRecordBytes(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	check := func(key, want string, get func() error) {
		t.Helper()
		if err := get(); err != nil {
			t.Fatal(err)
		}
		waitFill(c, key)
		s.mu.Lock()
		defer s.mu.Unlock()
		if got := string(s.data["test:"+key].data); got != want {
			t.Errorf("record = %s, want %s", got, want)
		}
	}
	ctx := context.Background()
	check("struct", `{"value":{"Name":"n","Values":{"a":[1]}},"fresh_until":0}`, func() error {
		_, err := c.Get(ctx, "struct", 0, value(sample{"n", map[string][]int{"a": {1}}}))
		return err
	})
	check("nil", `{"value":null,"fresh_until":0,"nil":true}`, func() error {
		_, err := c.Get(ctx, "nil", 0, value[*sample](nil))
		return err
	})
	check("proto", `{"value":"text","fresh_until":0}`, func() error {
		_, err := c.Get(ctx, "proto", 0, value(structpb.NewStringValue("text")))
		return err
	})
}

func TestForeignMarkerRejectsFill(t *testing.T) {
	c, s := newTestCache(t)
	defer c.Close()
	key := c.redisKey("k")
	s.data[markerKey(key)] = fakeValue{data: []byte("other")}
	if accepted, err := c.storeRedis(key, "ours", []byte("x"), time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil || accepted {
		t.Fatalf("accepted=%v err=%v", accepted, err)
	}
}

func TestAllowStalePerRead(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			c, _ := newTestCache(t)
			defer c.Close()
			c.local.set(c.redisKey("key"), staleEntry("stale"))
			started, release := make(chan struct{}), make(chan struct{})
			result := make(chan string, 1)
			go func() {
				v, err := c.Get(context.Background(), "key", time.Minute, blocked("fresh", started, release), AllowStale(allow))
				if err != nil {
					v = "error: " + err.Error()
				}
				result <- v
			}()
			<-started
			if allow {
				if got := <-result; got != "stale" {
					t.Fatalf("got %q", got)
				}
				close(release)
			} else {
				select {
				case got := <-result:
					t.Fatalf("strict returned early: %q", got)
				default:
				}
				close(release)
				if got := <-result; got != "fresh" {
					t.Fatalf("got %q", got)
				}
			}
			waitFill(c, "key")
		})
	}
}

func TestNilSurvivesTypeChanges(t *testing.T) {
	writer, store := newTestCache(t)
	defer writer.Close()
	mustGet(t, writer, "shape", value[*sample](nil))
	reader := newPeer(t, store)
	defer reader.Close()
	checkNilRead(t, reader, store, func(v sample) bool { return v.Name == "" && v.Values == nil })
	checkNilRead(t, reader, store, func(v *sample) bool { return v == nil })
	checkNilRead(t, reader, store, func(v *structpb.Value) bool { return v == nil })
}

// checkNilRead reads the nil record as T twice: the first read takes one Redis
// read and the second is a local hit.
func checkNilRead[T any](t *testing.T, c *Cache, store *fakeStore, zero func(T) bool) {
	t.Helper()
	reads := func() int {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.reads
	}
	before := reads()
	for i := range 2 {
		if got := mustGet(t, c, "shape", unexpected[T]); !zero(got) {
			t.Fatalf("read %d: %T = %v", i, got, got)
		}
		if got := reads(); got != before+1 {
			t.Fatalf("read %d as %v: redis reads=%d, want %d", i, reflect.TypeFor[T](), got, before+1)
		}
	}
}

func TestBusyLoadsDoNotDelayOtherKeys(t *testing.T) {
	c, _ := newTestCache(t)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	const busy = 16
	started := make(chan struct{}, busy)
	block := func(context.Context) (string, error) {
		started <- struct{}{}
		<-release
		return "unused", nil
	}
	for i := range busy {
		c.startFlight(ctx, c.redisKey(fmt.Sprintf("busy-%d", i)), time.Minute, block, false)
	}
	for range busy {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("busy loads did not all start")
		}
	}

	c.local.set(c.redisKey("outer"), staleEntry("stale"))
	nested := make(chan error, 1)
	outerLoader := func(context.Context) (string, error) {
		got, err := c.Get(ctx, "inner", time.Minute, value("inner"))
		if err == nil && got != "inner" {
			err = fmt.Errorf("nested value = %q", got)
		}
		nested <- err
		<-release
		return "fresh", nil
	}
	if got, err := c.Get(ctx, "outer", time.Minute, outerLoader); err != nil || got != "stale" {
		t.Fatalf("default stale = %q, %v", got, err)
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
		_, err := c.Get(cancelCtx, "cancel", time.Minute, blocked("late", cancelStarted, release))
		returned <- err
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
