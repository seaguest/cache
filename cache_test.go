package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	case "EVAL":
		switch args[0].(string) {
		case redisReadScript:
			s.reads++
			v, ttl := get(args[2].(string))
			return []any{v, ttl}, nil
		case redisClaimScript:
			key, mk := args[2].(string), args[3].(string)
			id := args[4].(string)
			v, _ := get(mk)
			if v == nil {
				s.data[mk] = fakeValue{data: []byte(id), expires: time.Now().Add(time.Hour)}
			}
			m, _ := get(mk)
			data, ttl := get(key)
			return []any{m, data, ttl}, nil
		case redisFillScript:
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
func newTestClient(tb testing.TB) (*client, *fakeStore) {
	s := &fakeStore{data: map[string]fakeValue{}}
	opts := newOptions(OnError(func(context.Context, error) {}))
	opts.namespace = "test"
	opts.separator = "#"
	opts.redisTTLFactor = 4
	opts.allowStale = true
	workCtx, cancelWork := context.WithCancel(context.Background())
	c := &client{workCtx: workCtx, cancelWork: cancelWork, rdb: fakeClient(tb, fakeConn{s}.DoContext), options: opts, mem: newLocal(), loads: map[string]*load{}, loadHandoff: make(chan loadRequest)}
	c.metric.prefix = "test:"
	c.metric.separator = "#"
	return c, s
}

// newPeer returns another client that shares store.
func newPeer(tb testing.TB, store *fakeStore) *client {
	c, _ := newTestClient(tb)
	c.rdb = fakeClient(tb, fakeConn{store}.DoContext)
	return c
}
func waitFill(c *client, key string) {
	c.mu.Lock()
	w := c.loads[c.namespacedKey(key)]
	c.mu.Unlock()
	if w != nil {
		<-w.done
	}
}

type sample struct {
	Name   string
	Values map[string][]int
}

func TestReadThroughAndIsolation(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	var loads atomic.Int32
	loader := func() (any, error) {
		loads.Add(1)
		return &sample{Name: "first", Values: map[string][]int{"a": {1, 2}}}, nil
	}
	var first, second sample
	if err := c.GetObject(context.Background(), "key", &first, time.Minute, loader); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "key")
	first.Values["a"][0] = 9
	if err := c.GetObject(context.Background(), "key", &second, time.Minute, loader); err != nil {
		t.Fatal(err)
	}
	if second.Values["a"][0] != 1 || loads.Load() != 1 {
		t.Fatalf("second=%+v loads=%d", second, loads.Load())
	}
	c.mem.clear()
	var third sample
	if err := c.GetObject(context.Background(), "key", &third, time.Minute, loader); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(second, third) || loads.Load() != 1 {
		t.Fatalf("L2=%+v loads=%d", third, loads.Load())
	}
}
func TestCancelDoesNotMutateDestination(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	start, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	var dst sample
	result := make(chan error, 1)
	go func() {
		result <- c.GetObject(ctx, "key", &dst, time.Minute, func() (any, error) { close(start); <-release; return sample{Name: "late"}, nil })
	}()
	<-start
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	dst.Name = "caller"
	close(release)
	waitFill(c, "key")
	if dst.Name != "caller" {
		t.Fatal(dst)
	}
}
func TestDeleteFencesLateLoad(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		var x string
		done <- c.GetObject(context.Background(), "key", &x, time.Minute, func() (any, error) { close(started); <-release; return "old", nil })
	}()
	<-started
	if err := c.Delete(context.Background(), "key"); err != nil {
		t.Fatal(err)
	}
	var fresh string
	if err := c.GetObject(context.Background(), "key", &fresh, time.Minute, func() (any, error) { return "new", nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "key")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c.mem.clear()
	var result string
	if err := c.GetObject(context.Background(), "key", &result, time.Minute, func() (any, error) { return "unexpected", nil }); err != nil {
		t.Fatal(err)
	}
	if result != "new" {
		t.Fatalf("got %q", result)
	}
}
func TestFailureUsesLocal(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	s.fail = true
	var x string
	if err := c.GetObject(context.Background(), "k", &x, time.Minute, func() (any, error) { return "ok", nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "k")
	if err := c.GetObject(context.Background(), "k", &x, time.Minute, func() (any, error) { t.Error("unexpected load"); return "", nil }); err != nil {
		t.Fatal(err)
	}
}
func TestProtoIsolation(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	p, _ := structpb.NewStruct(map[string]any{"nested": map[string]any{"n": "original"}})
	var first structpb.Struct
	if err := c.GetObject(context.Background(), "proto", &first, time.Minute, func() (any, error) { return p, nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "proto")
	first.Fields["nested"].GetStructValue().Fields["n"] = structpb.NewStringValue("changed")
	var second structpb.Struct
	if err := c.GetObject(context.Background(), "proto", &second, time.Minute, func() (any, error) { return nil, errors.New("unexpected") }); err != nil {
		t.Fatal(err)
	}
	if got := second.Fields["nested"].GetStructValue().Fields["n"].GetStringValue(); got != "original" {
		t.Fatal(got)
	}
	c.mem.clear()
	var third *structpb.Struct
	if err := c.GetObject(context.Background(), "proto", &third, time.Minute, func() (any, error) { return nil, errors.New("unexpected") }); err != nil {
		t.Fatal(err)
	}
	if third.GetFields()["nested"].GetStructValue().Fields["n"].GetStringValue() != "original" {
		t.Fatal(third)
	}
}
func TestNullResetsDestination(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	load := func() (any, error) { var s []string; return s, nil }
	for i := range 3 {
		if i == 2 {
			c.mem.clear()
		}
		dst := []string{"old"}
		if err := c.GetObject(context.Background(), "nil", &dst, time.Minute, load); err != nil {
			t.Fatal(err)
		}
		waitFill(c, "nil")
		if dst != nil {
			t.Fatalf("%d: %#v", i, dst)
		}
	}
}
func TestInvalidTTLAndTarget(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	load := func() (any, error) { return "value", nil }
	var out string
	for _, ttl := range []time.Duration{-time.Second, time.Millisecond} {
		if !errors.Is(c.GetObject(context.Background(), "k", &out, ttl, load), ErrInvalidTTL) {
			t.Fatal(ttl)
		}
	}
	if c.GetObject(context.Background(), "k", out, time.Second, load) == nil {
		t.Fatal("expected target error")
	}
}

func (c fakeConn) ReceiveContext(context.Context) (any, error) { return nil, nil }

func TestStaleWaiterRespectsDeadlineAndErrorPrecedence(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	key := c.namespacedKey("key")
	w := &load{staleReady: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{}), stale: &entry{value: "old", serveUntil: time.Now().Add(time.Minute)}, err: errors.New("source down")}
	close(w.staleReady)
	close(w.ready)
	close(w.done)
	var got string
	if err := c.waitLoad(context.Background(), key, w, &got, true); err != nil || got != "old" {
		t.Fatalf("usable stale = %q, %v", got, err)
	}
	w.stale = &entry{value: "old", serveUntil: time.Now().Add(-time.Second)}
	if err := c.waitLoad(context.Background(), key, w, &got, true); err == nil || err.Error() != "source down" {
		t.Fatalf("expired stale error %v", err)
	}
	w.err = nil
	w.result = &entry{value: "new"}
	w.stale = &entry{value: "old", serveUntil: time.Now().Add(time.Minute)}
	if err := c.waitLoad(context.Background(), key, w, &got, true); err != nil || got != "new" {
		t.Fatalf("fresh result = %q, %v", got, err)
	}
}
func TestProtoExplicitNullOnRedis(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	v := structpb.NewNullValue()
	load := func() (any, error) { return v, nil }
	var first structpb.Value
	if err := c.GetObject(context.Background(), "nullproto", &first, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "nullproto")
	c.mem.clear()
	var second structpb.Value
	if err := c.GetObject(context.Background(), "nullproto", &second, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	if _, ok := second.Kind.(*structpb.Value_NullValue); !ok {
		t.Fatalf("expected explicit null, got %v", &second)
	}
}

func TestFillDeadlineIncludesConnectionWait(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	key := c.namespacedKey("deadline")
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
		_, err := c.fillRedis(key, "id", []byte(`{"value":"old","fresh_until":1}`), deadline, deadline)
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
	c, _ := newTestClient(t)
	var gets atomic.Int32
	c.rdb = fakeClient(t, func(context.Context, string, ...any) (any, error) { gets.Add(1); return nil, errors.New("unexpected") })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(c.Delete(ctx, "x"), context.Canceled) {
		t.Fatal("expected canceled")
	}
	c.Close()
	if !errors.Is(c.Delete(context.Background(), "x"), errClosed) {
		t.Fatal("expected closed")
	}
	if gets.Load() != 0 {
		t.Fatalf("acquired %d times", gets.Load())
	}
}

func TestProtoExplicitNullPointerOnRedis(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	v := structpb.NewNullValue()
	load := func() (any, error) { return v, nil }
	var first *structpb.Value
	if err := c.GetObject(context.Background(), "nullptrproto", &first, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "nullptrproto")
	c.mem.clear()
	var second *structpb.Value
	if err := c.GetObject(context.Background(), "nullptrproto", &second, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	if second == nil {
		t.Fatal("explicit null message became nil pointer")
	}
	if _, ok := second.Kind.(*structpb.Value_NullValue); !ok {
		t.Fatalf("expected explicit null, got %v", second)
	}
}
func TestNilProtoPointerIsDistinctFromExplicitNull(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	var nilMessage *structpb.Value
	loader := func() (any, error) { return nilMessage, nil }
	for i := range 3 {
		if i == 2 {
			c.mem.clear()
		}
		dst := structpb.NewStringValue("old")
		if err := c.GetObject(context.Background(), "nilproto", &dst, time.Minute, loader); err != nil {
			t.Fatal(err)
		}
		waitFill(c, "nilproto")
		if dst != nil {
			t.Fatalf("path %d: got %v", i, dst)
		}
	}
	s.mu.Lock()
	raw := append([]byte(nil), s.data[c.namespacedKey("nilproto")].data...)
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
	c, s := newTestClient(t)
	defer c.Close()
	var dst []string
	if err := c.GetObject(context.Background(), "nil-list", &dst, time.Minute, func() (any, error) { var v []string; return v, nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "nil-list")
	s.mu.Lock()
	raw := append([]byte(nil), s.data[c.namespacedKey("nil-list")].data...)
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
	c, s := newTestClient(t)
	defer c.Close()
	key := c.namespacedKey("mixed")
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"value":"old","fresh_until":%d}`, time.Now().Add(-time.Second).UnixMilli())), expires: time.Now().Add(time.Minute)}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	loader := func() (any, error) { calls.Add(1); close(started); <-release; return "new", nil }
	strict := make(chan string, 1)
	failure := make(chan error, 1)
	go func() {
		var v string
		err := c.GetObject(context.Background(), "mixed", &v, time.Minute, loader, AllowStale(false))
		strict <- v
		failure <- err
	}()
	<-started
	var stale string
	if err := c.GetObject(context.Background(), "mixed", &stale, time.Minute, loader); err != nil || stale != "old" {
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
	c, _ := newTestClient(t)
	started, release := make(chan struct{}), make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		var value string
		returned <- c.GetObject(context.Background(), "k", &value, time.Minute, func() (any, error) { close(started); <-release; return "late", nil })
	}()
	<-started
	c.mu.Lock()
	work := c.loads[c.namespacedKey("k")]
	c.mu.Unlock()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(<-returned, errClosed) {
		t.Fatal("waiter was not closed")
	}
	close(release)
	<-work.done
	if c.mem.get(c.namespacedKey("k")) != nil {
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
			c, s := newTestClient(t)
			defer c.Close()
			key := c.namespacedKey("key")
			s.data[key] = fakeValue{data: tc.body, expires: time.Now().Add(time.Minute)}
			var dst int
			if err := c.GetObject(context.Background(), "key", &dst, time.Minute, func() (any, error) { return 42, nil }); err != nil || dst != 42 {
				t.Fatalf("value=%d error=%v", dst, err)
			}
			waitFill(c, "key")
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
	c := New(rdb, Disabled(true)).(*client)
	defer c.Close()
	start, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	dst := "initial"
	go func() {
		result <- c.GetObject(ctx, "key", &dst, time.Second, func() (any, error) { close(start); <-release; return "late", nil })
	}()
	<-start
	cancel()
	if !errors.Is(<-result, context.Canceled) {
		t.Fatal("expected canceled")
	}
	dst = "caller"
	close(release)
	if dst != "caller" || gets.Load() != 0 {
		t.Fatalf("dst=%q gets=%d", dst, gets.Load())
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
	target := reflect.TypeFor[string]()
	raw := []byte(fmt.Sprintf(`{"value":"v","fresh_until":%d}`, now.Add(time.Minute).UnixMilli()))
	e, err := decodeEntry(raw, 1000, now, target)
	if err != nil {
		t.Fatal(err)
	}
	if !e.serveUntil.Equal(now.Add(time.Second)) || e.freshUntil.After(e.serveUntil) {
		t.Fatalf("fresh=%v serve=%v", e.freshUntil, e.serveUntil)
	}
	zero := []byte(`{"value":"v","fresh_until":0}`)
	e, err = decodeEntry(zero, -1, now, target)
	if err != nil || !e.freshUntil.Equal(now.Add(time.Minute)) || !e.serveUntil.Equal(e.freshUntil) {
		t.Fatalf("zero=%+v err=%v", e, err)
	}
}
func TestOversizedReplacementRemovesOldEntry(t *testing.T) {
	l := newLocal()
	l.set("same", &entry{value: "old", size: 1})
	l.set("other", &entry{value: "keep", size: 1})
	l.set("same", &entry{value: "huge", size: localBudget + 1})
	if l.get("same") != nil || l.get("other") == nil {
		t.Fatal("oversized replacement retained old or evicted another key")
	}
}

func TestOneClientMultipleTypesAndTenants(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	ctx := context.Background()
	var first string
	var second int
	if err := c.GetObject(ctx, "tenant-a:profile", &first, time.Minute, func() (any, error) { return "Ada", nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.GetObject(ctx, "tenant-b:balance", &second, time.Minute, func() (any, error) { return 42, nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "tenant-a:profile")
	waitFill(c, "tenant-b:balance")
	if first != "Ada" || second != 42 {
		t.Fatalf("first=%q second=%d", first, second)
	}
}
func TestSnapshotDoesNotRetainLoaderObject(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	source := &sample{Name: "first", Values: map[string][]int{"x": {1}}}
	var first sample
	if err := c.GetObject(context.Background(), "k", &first, time.Minute, func() (any, error) { return source, nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "k")
	source.Values["x"][0] = 9
	var again sample
	if err := c.GetObject(context.Background(), "k", &again, time.Minute, func() (any, error) { return nil, errors.New("unexpected") }); err != nil {
		t.Fatal(err)
	}
	if again.Values["x"][0] != 1 {
		t.Fatal("cache retained source object")
	}
}
func TestTypeMismatchDoesNotMutateDestinationOrStore(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	dst := 42
	err := c.GetObject(context.Background(), "k", &dst, time.Minute, func() (any, error) { return "wrong", nil })
	if err == nil || dst != 42 {
		t.Fatalf("dst=%d err=%v", dst, err)
	}
	waitFill(c, "k")
	s.mu.Lock()
	_, ok := s.data[c.namespacedKey("k")]
	s.mu.Unlock()
	if ok {
		t.Fatal("invalid value was stored")
	}
}

func TestMixedPoliciesDefaultFirst(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	key := c.namespacedKey("mixed-default")
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"value":"old","fresh_until":%d}`, time.Now().Add(-time.Second).UnixMilli())), expires: time.Now().Add(time.Minute)}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	loader := func() (any, error) { calls.Add(1); close(started); <-release; return "new", nil }
	var stale string
	if err := c.GetObject(context.Background(), "mixed-default", &stale, time.Minute, loader); err != nil || stale != "old" {
		t.Fatalf("stale=%q err=%v", stale, err)
	}
	<-started
	strict := make(chan string, 1)
	failure := make(chan error, 1)
	waitCtx := &signalingContext{Context: context.Background(), entered: make(chan struct{})}
	go func() {
		var value string
		err := c.GetObject(waitCtx, "mixed-default", &value, time.Minute, loader, AllowStale(false))
		strict <- value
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
		c, s := newTestClient(t)
		defer c.Close()
		s.fail = true
		var reports atomic.Int32
		c.options.onError = func(context.Context, error) { reports.Add(1) }
		var dst string
		if err := c.GetObject(context.Background(), "k", &dst, time.Minute, func() (any, error) { return "value", nil }); err != nil || dst != "value" {
			t.Fatal(dst, err)
		}
		waitFill(c, "k")
		s.mu.Lock()
		calls := s.calls
		s.mu.Unlock()
		if calls != 1 || reports.Load() != 1 {
			t.Fatalf("redis calls=%d reports=%d", calls, reports.Load())
		}
		if c.mem.get(c.namespacedKey("k")) == nil {
			t.Fatal("successful source was not installed locally")
		}
	})
	t.Run("write-failure", func(t *testing.T) {
		c, s := newTestClient(t)
		defer c.Close()
		s.failSet = true
		var reports atomic.Int32
		c.options.onError = func(context.Context, error) { reports.Add(1) }
		var dst string
		if err := c.GetObject(context.Background(), "k", &dst, time.Minute, func() (any, error) { return "value", nil }); err != nil || dst != "value" {
			t.Fatal(dst, err)
		}
		waitFill(c, "k")
		if reports.Load() != 1 || c.mem.get(c.namespacedKey("k")) == nil {
			t.Fatalf("reports=%d local=%v", reports.Load(), c.mem.get(c.namespacedKey("k")))
		}
	})
}

func TestOutageRepeatedFreshnessWindows(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	s.fail = true
	var count atomic.Int32
	load := func() (any, error) { return int(count.Add(1)), nil }
	var value int
	if err := c.GetObject(context.Background(), "outage", &value, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "outage")
	for range 3 {
		e := c.mem.get(c.namespacedKey("outage"))
		if e == nil {
			t.Fatal("missing local entry")
		}
		e.freshUntil = time.Now().Add(-time.Second)
		if err := c.GetObject(context.Background(), "outage", &value, time.Minute, load); err != nil {
			t.Fatal(err)
		}
		waitFill(c, "outage")
		for range 50 {
			if err := c.GetObject(context.Background(), "outage", &value, time.Minute, load); err != nil {
				t.Fatal(err)
			}
		}
	}
	if count.Load() != 4 {
		t.Fatalf("source calls=%d, want one initial plus three refreshes", count.Load())
	}
}
func TestLoaderPanicEndsFlightAndNextReadRecovers(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	var dst string
	err := c.GetObject(context.Background(), "k", &dst, time.Minute, func() (any, error) { panic("broken") })
	if err == nil {
		t.Fatal("panic should become an error")
	}
	waitFill(c, "k")
	err = c.GetObject(context.Background(), "k", &dst, time.Minute, func() (any, error) { return "recovered", nil })
	if err != nil || dst != "recovered" {
		t.Fatalf("dst=%q err=%v", dst, err)
	}
}

type customValue struct{ Value string }

func (v *customValue) DeepCopy() any { return &customValue{Value: v.Value} }
func TestCustomCopyAndEncodingFailure(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	source := &customValue{Value: "original"}
	var dst customValue
	if err := c.GetObject(context.Background(), "custom", &dst, time.Minute, func() (any, error) { return source, nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "custom")
	source.Value = "mutated"
	var hit customValue
	if err := c.GetObject(context.Background(), "custom", &hit, time.Minute, func() (any, error) { return nil, errors.New("unexpected") }); err != nil || hit.Value != "original" {
		t.Fatalf("hit=%+v err=%v", hit, err)
	}
	var target struct{ Function func() }
	target.Function = func() {}
	err := c.GetObject(context.Background(), "bad", &target, time.Minute, func() (any, error) { return struct{ Function func() }{Function: func() {}}, nil })
	if err == nil || target.Function == nil {
		t.Fatal("encoding failure modified target or succeeded")
	}
}

func TestLocalStaleRefreshesFromFreshRedis(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	key := c.namespacedKey("item")
	c.mem.set(key, &entry{value: "old", size: 3, freshUntil: time.Now().Add(-time.Second), serveUntil: time.Now().Add(time.Minute)})
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"value":"new","fresh_until":%d}`, time.Now().Add(time.Minute).UnixMilli())), expires: time.Now().Add(4 * time.Minute)}
	var calls atomic.Int32
	load := func() (any, error) { calls.Add(1); return "unexpected", nil }
	var value string
	if err := c.GetObject(context.Background(), "item", &value, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "item")
	if err := c.GetObject(context.Background(), "item", &value, time.Minute, load); err != nil || value != "new" || calls.Load() != 0 {
		t.Fatalf("value=%q calls=%d err=%v", value, calls.Load(), err)
	}
}
func TestZeroTTLRechecksRedisAndFactorOne(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	var loads atomic.Int32
	load := func() (any, error) { loads.Add(1); return "value", nil }
	var dst string
	if err := c.GetObject(context.Background(), "permanent", &dst, 0, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "permanent")
	e := c.mem.get(c.namespacedKey("permanent"))
	e.freshUntil = time.Now().Add(-time.Second)
	e.serveUntil = e.freshUntil
	s.mu.Lock()
	before := s.reads
	s.mu.Unlock()
	if err := c.GetObject(context.Background(), "permanent", &dst, 0, load); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	after := s.reads
	s.mu.Unlock()
	if after != before+1 || loads.Load() != 1 {
		t.Fatalf("redis reads=%d source calls=%d", after-before, loads.Load())
	}
	c.options.redisTTLFactor = 1
	if err := c.GetObject(context.Background(), "factor-one", &dst, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "factor-one")
	e = c.mem.get(c.namespacedKey("factor-one"))
	if e.freshUntil.After(e.serveUntil) || e.serveUntil.Sub(e.freshUntil) > time.Millisecond {
		t.Fatalf("fresh=%v serve=%v", e.freshUntil, e.serveUntil)
	}
}

func TestDeleteFailurePreservesResultBoundary(t *testing.T) {
	for _, publishFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("publish=%v", publishFailure), func(t *testing.T) {
			c, s := newTestClient(t)
			defer c.Close()
			key := c.namespacedKey("k")
			s.data[key] = fakeValue{data: []byte("old")}
			c.mem.set(key, &entry{value: "old", size: 3})
			s.fail = !publishFailure
			s.failPublish = publishFailure
			ctx := context.WithValue(context.Background(), struct{}{}, "request")
			var reports int
			c.options.onError = func(got context.Context, err error) {
				if got != ctx || err == nil {
					t.Errorf("wrong callback: %v %v", got, err)
				}
				reports++
			}
			if err := c.Delete(ctx, "k"); err == nil {
				t.Fatal("expected error")
			}
			if (reports == 1) != publishFailure {
				t.Fatalf("reports=%d", reports)
			}
			if c.mem.get(key) != nil {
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
	c, s := newTestClient(t)
	entered, release := make(chan struct{}), make(chan struct{})
	c.rdb = fakeClient(t, func(ctx context.Context, cmd string, args ...any) (any, error) {
		close(entered)
		<-release
		return fakeConn{s}.DoContext(ctx, cmd, args...)
	})
	result := make(chan error, 1)
	go func() {
		var dst string
		result <- c.GetObject(context.Background(), "k", &dst, time.Minute, func() (any, error) { t.Error("loader started after close"); return "late", nil })
	}()
	<-entered
	c.mu.Lock()
	work := c.loads[c.namespacedKey("k")]
	c.mu.Unlock()
	c.Close()
	if !errors.Is(<-result, errClosed) {
		t.Fatal("waiter did not close")
	}
	close(release)
	<-work.done
	s.mu.Lock()
	calls := s.calls
	s.mu.Unlock()
	if calls != 0 {
		t.Fatalf("redis calls after close: %d", calls)
	}
}

func TestConcurrentWaitersHaveIndependentSnapshots(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	started, release := make(chan struct{}), make(chan struct{})
	source := &sample{Name: "original", Values: map[string][]int{"n": {1}}}
	var calls atomic.Int32
	load := func() (any, error) { calls.Add(1); close(started); <-release; return source, nil }
	results := make(chan *sample, 2)
	errs := make(chan error, 2)
	run := func(ctx context.Context) {
		var dst *sample
		err := c.GetObject(ctx, "k", &dst, time.Minute, load)
		results <- dst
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
	var hit sample
	if err := c.GetObject(context.Background(), "k", &hit, time.Minute, load); err != nil || hit.Values["n"][0] != 1 {
		t.Fatalf("hit=%+v err=%v", hit, err)
	}
}

type cyclicValue struct{ Next *cyclicValue }

func TestCyclicSourceReturnsEncodingError(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	source := &cyclicValue{}
	source.Next = source
	original := &cyclicValue{}
	dst := original
	err := c.GetObject(context.Background(), "cycle", &dst, time.Minute, func() (any, error) { return source, nil })
	if err == nil || dst != original {
		t.Fatalf("error=%v dst changed=%v", err, dst != original)
	}
}

func TestFillMarkerLongLoadAndExpiry(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			c, s := newTestClient(t)
			defer c.Close()
			started, release := make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			go func() {
				var dst string
				result <- c.GetObject(context.Background(), "slow", &dst, time.Hour, func() (any, error) { close(started); <-release; return "value", nil })
			}()
			<-started
			c.mu.Lock()
			work := c.loads[c.namespacedKey("slow")]
			c.mu.Unlock()
			marker := markerKey(c.namespacedKey("slow"))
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
			<-work.done
			s.mu.Lock()
			_, stored := s.data[c.namespacedKey("slow")]
			s.mu.Unlock()
			local := c.mem.get(c.namespacedKey("slow")) != nil
			if stored == expired || local == expired {
				t.Fatalf("expired=%v shared=%v local=%v", expired, stored, local)
			}
		})
	}
}

func TestLocalLRUCapacityAndReload(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	now := time.Now().Add(time.Hour)
	put := func(k string) {
		c.mem.set(c.namespacedKey(k), &entry{value: k, size: localBudget/2 - 100, freshUntil: now, serveUntil: now})
	}
	put("a")
	put("b")
	if c.mem.get(c.namespacedKey("a")) == nil {
		t.Fatal("a absent")
	}
	put("c")
	if c.mem.get(c.namespacedKey("b")) != nil || c.mem.get(c.namespacedKey("a")) == nil || c.mem.get(c.namespacedKey("c")) == nil {
		t.Fatal("wrong eviction")
	}
	var count atomic.Int32
	var got string
	if err := c.GetObject(context.Background(), "b", &got, time.Minute, func() (any, error) { count.Add(1); return "reloaded", nil }); err != nil || got != "reloaded" || count.Load() != 1 {
		t.Fatalf("got=%q loads=%d err=%v", got, count.Load(), err)
	}
	waitFill(c, "b")
	if err := c.GetObject(context.Background(), "b", &got, time.Minute, func() (any, error) { count.Add(1); return "unexpected", nil }); err != nil || count.Load() != 1 {
		t.Fatalf("second loads=%d err=%v", count.Load(), err)
	}
}

func TestFirstWaiterCancellationKeepsSharedLoad(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	load := func() (any, error) { calls.Add(1); close(started); <-release; return "value", nil }
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { var dst string; first <- c.GetObject(ctx, "key", &dst, time.Minute, load) }()
	<-started
	waitCtx := &signalingContext{Context: context.Background(), entered: make(chan struct{})}
	second := make(chan error, 1)
	var dst string
	go func() { second <- c.GetObject(waitCtx, "key", &dst, time.Minute, load) }()
	<-waitCtx.entered
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	if err := <-second; err != nil || dst != "value" || calls.Load() != 1 {
		t.Fatalf("value=%q calls=%d err=%v", dst, calls.Load(), err)
	}
}

func TestCompletedFailedLoadIsNotReused(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	old := &load{ready: make(chan struct{}), staleReady: make(chan struct{}), done: make(chan struct{})}
	old.publish(nil, errors.New("previous failure"))
	c.mu.Lock()
	c.loads[c.namespacedKey("k")] = old
	c.mu.Unlock()
	var got string
	var calls atomic.Int32
	err := c.GetObject(context.Background(), "k", &got, time.Minute, func() (any, error) { calls.Add(1); return "recovered", nil })
	if err != nil || got != "recovered" || calls.Load() != 1 {
		t.Fatalf("value=%q calls=%d err=%v", got, calls.Load(), err)
	}
	waitFill(c, "k")
}

func TestMetricsReflectActualCacheOperations(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	var mu sync.Mutex
	counts := map[string]int{}
	c.metric.onMetric = func(key, object, metric string, _ int, _ time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		if key != "kind#key" || object != "kind" {
			t.Errorf("key=%q object=%q", key, object)
		}
		counts[metric]++
	}
	var dst string
	loader := func() (any, error) { return "value", nil }
	if err := c.GetObject(context.Background(), "kind#key", &dst, time.Minute, loader); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "kind#key")
	if err := c.GetObject(context.Background(), "kind#key", &dst, time.Minute, loader); err != nil {
		t.Fatal(err)
	}
	key := c.namespacedKey("kind#key")
	w := &load{}
	c.mu.Lock()
	c.loads[key] = w
	c.mu.Unlock()
	c.install(key, w, &entry{value: "large", size: localBudget + 1})
	c.mu.Lock()
	delete(c.loads, key)
	c.mu.Unlock()
	s.mu.Lock()
	s.data[markerKey(key)] = fakeValue{data: []byte("other")}
	s.mu.Unlock()
	if accepted, err := c.fillRedis(key, "ours", []byte("x"), time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil || accepted {
		t.Fatalf("accepted=%v err=%v", accepted, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for metric, want := range map[string]int{MetricTypeGetMemMiss: 1, MetricTypeGetRedisMiss: 1, MetricTypeLoad: 1, MetricTypeSetMem: 1, MetricTypeSetRedis: 1, MetricTypeGetMemHit: 1} {
		if counts[metric] != want {
			t.Errorf("%s=%d want=%d", metric, counts[metric], want)
		}
	}
}

func TestAllowStalePerReadOverridesClient(t *testing.T) {
	for _, tc := range []struct {
		name         string
		client, read bool
	}{{"strict-read", true, false}, {"stale-read", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestClient(t)
			defer c.Close()
			c.options.allowStale = tc.client
			c.mem.set(c.namespacedKey("key"), &entry{value: "stale", size: 5, freshUntil: time.Now().Add(-time.Minute), serveUntil: time.Now().Add(time.Minute)})
			started, release := make(chan struct{}), make(chan struct{})
			result := make(chan string, 1)
			go func() {
				var value string
				err := c.GetObject(context.Background(), "key", &value, time.Minute, func() (any, error) { close(started); <-release; return "fresh", nil }, AllowStale(tc.read))
				if err != nil {
					result <- "error: " + err.Error()
					return
				}
				result <- value
			}()
			<-started
			if tc.read {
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

func TestNilSurvivesDestinationShapeChanges(t *testing.T) {
	t.Run("struct", func(t *testing.T) {
		testNilShape(t, func() *sample { return &sample{Name: "previous"} }, func(v *sample) bool { return v.Name == "" })
	})
	t.Run("protobuf", func(t *testing.T) {
		testNilShape(t, func() *structpb.Value { return structpb.NewStringValue("previous") }, func(v *structpb.Value) bool { return v.Kind == nil })
	})
}

func testNilShape[T any](t *testing.T, seed func() *T, zero func(*T) bool) {
	t.Helper()
	writer, store := newTestClient(t)
	defer writer.Close()
	var source *T
	var initial *T
	if err := writer.GetObject(context.Background(), "shape", &initial, time.Minute, func() (any, error) { return source, nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(writer, "shape")
	reader := newPeer(t, store)
	defer reader.Close()
	var loads atomic.Int32
	unexpected := func() (any, error) { loads.Add(1); return seed(), nil }
	store.mu.Lock()
	readsBefore := store.reads
	store.mu.Unlock()
	value := seed()
	if err := reader.GetObject(context.Background(), "shape", value, time.Minute, unexpected); err != nil {
		t.Fatal(err)
	}
	if !zero(value) {
		t.Fatalf("value destination not reset: %+v", value)
	}
	waitFill(reader, "shape")
	store.mu.Lock()
	reads := store.reads
	store.mu.Unlock()
	pointer := seed()
	if err := reader.GetObject(context.Background(), "shape", &pointer, time.Minute, unexpected); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	readsAfter := store.reads
	store.mu.Unlock()
	if pointer != nil || loads.Load() != 0 || reads != readsBefore+1 || readsAfter != reads {
		t.Fatalf("pointer=%v loads=%d redis reads=%d->%d->%d", pointer, loads.Load(), readsBefore, reads, readsAfter)
	}
}

func TestCachedTypeMismatchPreservesDestination(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	c.mem.set(c.namespacedKey("key"), &entry{value: "wrong type", freshUntil: time.Now().Add(time.Minute)})
	dst := sample{Name: "unchanged"}
	var loaded atomic.Bool
	err := c.GetObject(context.Background(), "key", &dst, time.Minute, func() (any, error) {
		loaded.Store(true)
		return sample{Name: "loaded"}, nil
	})
	if err == nil || dst.Name != "unchanged" || loaded.Load() {
		t.Fatalf("err=%v dst=%+v loaded=%t", err, dst, loaded.Load())
	}
}

func TestEncodeRecordRoundTrip(t *testing.T) {
	value := map[string][]string{"special": {"<&\u2028>"}, "empty": {}}
	until := time.UnixMilli(1700000000123)
	body, _, err := encodeRecord(value, until)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := decodeEntry(body, int64(time.Hour/time.Millisecond), until.Add(-time.Minute), reflect.TypeOf(value))
	if err != nil || !reflect.DeepEqual(entry.value, value) || !entry.freshUntil.Equal(until) {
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
			c, _ := newTestClient(t)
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

// checkReadPaths compares the first read, the L1 hit, a second client's Redis
// hit and that client's L1 hit with want.
func checkReadPaths[T any](t *testing.T, load func() any, view func(*T) any, want any) {
	t.Helper()
	writer, store := newTestClient(t)
	defer writer.Close()
	reader := newPeer(t, store)
	defer reader.Close()
	var loads atomic.Int32
	loader := func() (any, error) { loads.Add(1); return load(), nil }
	for i, c := range []*client{writer, writer, reader, reader} {
		dst := new(T)
		if err := c.GetObject(context.Background(), "key", dst, time.Minute, loader); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		waitFill(c, "key")
		if got := view(dst); !reflect.DeepEqual(got, want) {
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
		checkReadPaths(t, func() any { return *number() }, func(v *big.Int) any { return v.String() }, digits)
	})
	t.Run("big-int-pointer", func(t *testing.T) {
		checkReadPaths(t, func() any { return number() }, func(v **big.Int) any { return (*v).String() }, digits)
	})
	t.Run("netip", func(t *testing.T) {
		checkReadPaths(t, func() any { return netip.MustParseAddr("10.1.2.3") }, whole[netip.Addr], netip.AddrFrom4([4]byte{10, 1, 2, 3}))
	})
	t.Run("private-slice-and-map", func(t *testing.T) {
		checkReadPaths(t, func() any { return &privateValue{"n", []int{1}, map[string]int{"a": 1}} }, whole[privateValue], privateValue{Name: "n"})
	})
	t.Run("json-dash", func(t *testing.T) {
		checkReadPaths(t, func() any { return &dashValue{"n", []int{1}} }, whole[dashValue], dashValue{Name: "n"})
	})
	t.Run("int-in-any", func(t *testing.T) {
		checkReadPaths(t, func() any { return &anyValue{7, int64(1<<53 + 1)} }, whole[anyValue], anyValue{float64(7), float64(1 << 53)})
	})
	t.Run("nested-proto-by-value", func(t *testing.T) {
		load := func() any {
			holder := &protoHolder{}
			holder.V.Kind = &structpb.Value_NumberValue{NumberValue: 2}
			return reflect.ValueOf(holder).Elem().Interface()
		}
		checkReadPaths(t, load, func(v *protoHolder) any { return v.V.GetNumberValue() }, float64(2))
	})
	t.Run("pointer-receiver-marshaler", func(t *testing.T) {
		checkReadPaths(t, func() any { return pointerMarshaler{3} }, whole[pointerMarshaler], pointerMarshaler{3})
	})
	t.Run("time-with-zone", func(t *testing.T) {
		load := func() any {
			return time.Date(2027, 1, 2, 3, 4, 5, 6, time.FixedZone("named", 5*3600+45*60))
		}
		view := func(v *time.Time) any {
			zone, _ := v.Zone()
			return []string{v.Format(time.RFC3339Nano), zone}
		}
		checkReadPaths(t, load, view, []string{"2027-01-02T03:04:05.000000006+05:45", ""})
	})
	t.Run("nil-and-empty", func(t *testing.T) {
		checkReadPaths(t, func() any {
			return &collectionsValue{EmptyList: []int{}, EmptyMap: map[string]int{}}
		}, whole[collectionsValue], collectionsValue{nil, []int{}, nil, map[string]int{}})
	})
}

func TestUndecodableValueIsNotStored(t *testing.T) {
	c, s := newTestClient(t)
	defer c.Close()
	// An interface field encodes, but JSON cannot decode into it.
	type holder struct{ Value fmt.Stringer }
	dst := holder{Value: time.Second}
	var loads int
	loader := func() (any, error) { loads++; return &holder{Value: time.Minute}, nil }
	for range 2 {
		err := c.GetObject(context.Background(), "key", &dst, time.Minute, loader)
		var typeError *json.UnmarshalTypeError
		if !errors.As(err, &typeError) || dst.Value != time.Second {
			t.Fatalf("dst=%v err=%v", dst.Value, err)
		}
		waitFill(c, "key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, stored := s.data[c.namespacedKey("key")]
	if stored || s.fills != 0 || c.mem.get(c.namespacedKey("key")) != nil || loads != 2 {
		t.Fatalf("stored=%v fills=%d loads=%d", stored, s.fills, loads)
	}
}

func TestMutationDuringReadsAndDeletes(t *testing.T) {
	c, _ := newTestClient(t)
	defer c.Close()
	ctx := context.Background()
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 50 {
				var source *sample
				var got sample
				err := c.GetObject(ctx, "key", &got, time.Minute, func() (any, error) {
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
