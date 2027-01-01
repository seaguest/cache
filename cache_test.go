package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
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

func (c fakeConn) Close() error                                   { return nil }
func (c fakeConn) Err() error                                     { return nil }
func (c fakeConn) Do(string, ...interface{}) (interface{}, error) { panic("unexpected Do") }
func (c fakeConn) Send(string, ...interface{}) error              { return nil }
func (c fakeConn) Flush() error                                   { return nil }
func (c fakeConn) Receive() (interface{}, error)                  { return nil, nil }
func (c fakeConn) DoContext(ctx context.Context, cmd string, args ...interface{}) (interface{}, error) {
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
			return v.data, -1
		}
		d := time.Until(v.expires)
		if d <= 0 {
			delete(s.data, key)
			return nil, -2
		}
		return v.data, d.Milliseconds()
	}
	switch cmd {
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
			if v == nil || string(v.([]byte)) != args[4].(string) {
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
func newTestClient() (*client, *fakeStore) {
	s := &fakeStore{data: map[string]fakeValue{}}
	opts := newOptions(GetConn(func() redis.Conn { return fakeConn{s} }), OnError(func(context.Context, error) {}))
	opts.Namespace = "test"
	opts.Separator = "#"
	opts.RedisTTLFactor = 4
	opts.GetPolicy = GetPolicyReturnExpired
	c := &client{options: opts, mem: newLocal(), loads: map[string]*load{}, done: make(chan struct{})}
	c.metric.namespace = "test"
	c.metric.separator = "#"
	return c, s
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
	c, _ := newTestClient()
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
	c, _ := newTestClient()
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
	c, _ := newTestClient()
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
	c, s := newTestClient()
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
	c, _ := newTestClient()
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
	c, _ := newTestClient()
	defer c.Close()
	load := func() (any, error) { var s []string; return s, nil }
	for i := 0; i < 3; i++ {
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
	c, _ := newTestClient()
	defer c.Close()
	load := func() (any, error) { return "value", nil }
	var out string
	for _, ttl := range []time.Duration{-time.Second, time.Millisecond} {
		if !errors.Is(c.GetObject(context.Background(), "k", &out, ttl, load), ErrIllegalTTL) {
			t.Fatal(ttl)
		}
	}
	if c.GetObject(context.Background(), "k", out, time.Second, load) == nil {
		t.Fatal("expected target error")
	}
}

func (c fakeConn) ReceiveContext(context.Context) (interface{}, error) { return nil, nil }

func TestStaleWaiterRespectsDeadlineAndErrorPrecedence(t *testing.T) {
	c, _ := newTestClient()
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
	c, _ := newTestClient()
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
	c, s := newTestClient()
	defer c.Close()
	key := c.namespacedKey("deadline")
	s.data[markerKey(key)] = fakeValue{data: []byte("id"), expires: time.Now().Add(time.Hour)}
	entered, release := make(chan struct{}), make(chan struct{})
	c.options.GetConn = func() redis.Conn { close(entered); <-release; return fakeConn{s} }
	deadline := time.Now().Add(50 * time.Millisecond)
	result := make(chan error, 1)
	go func() {
		_, err := c.fillRedis(key, "id", []byte(`{"object":"old","expire_at":1}`), deadline, deadline)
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
	c, _ := newTestClient()
	var gets atomic.Int32
	c.options.GetConn = func() redis.Conn { gets.Add(1); return nil }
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
	c, _ := newTestClient()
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
func TestProtoNullWireShapes(t *testing.T) {
	var n *structpb.Value
	for _, v := range []any{n, structpb.NewNullValue(), nil} {
		b, e := json.Marshal(newItem(v, time.Minute))
		t.Logf("%T %s err=%v", v, b, e)
	}
}

func TestNilProtoPointerIsDistinctFromExplicitNull(t *testing.T) {
	c, s := newTestClient()
	defer c.Close()
	var nilMessage *structpb.Value
	loader := func() (any, error) { return nilMessage, nil }
	for i := 0; i < 3; i++ {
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
	if item["value_nil"] != true {
		t.Fatalf("no nil discriminator: %s", raw)
	}
}
func TestOrdinaryNilDoesNotAddDiscriminator(t *testing.T) {
	c, s := newTestClient()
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
	if _, ok := item["value_nil"]; ok {
		t.Fatalf("unexpected discriminator: %s", raw)
	}
}

func TestMixedPoliciesShareRefresh(t *testing.T) {
	c, s := newTestClient()
	defer c.Close()
	key := c.namespacedKey("mixed")
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"object":"old","size":0,"expire_at":%d}`, time.Now().Add(-time.Second).UnixMilli())), expires: time.Now().Add(time.Minute)}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	loader := func() (any, error) { calls.Add(1); close(started); <-release; return "new", nil }
	strict := make(chan string, 1)
	failure := make(chan error, 1)
	go func() {
		var v string
		err := c.GetObject(context.Background(), "mixed", &v, time.Minute, loader, GetPolicy(GetPolicyReloadOnExpiry))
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
	c, _ := newTestClient()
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
		{"malformed-expiry", []byte(`{"object":42,"expire_at":"broken"}`), true},
		{"incompatible", []byte(fmt.Sprintf(`{"object":{"Name":"other"},"size":0,"expire_at":%d}`, time.Now().Add(time.Minute).UnixMilli())), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := newTestClient()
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
	c := New(Disabled(true), GetConn(func() redis.Conn { gets.Add(1); return nil })).(*client)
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
	target := reflect.TypeOf("")
	raw := []byte(fmt.Sprintf(`{"object":"v","size":0,"expire_at":%d}`, now.Add(time.Minute).UnixMilli()))
	e, err := decodeEntry(raw, 1000, now, target)
	if err != nil {
		t.Fatal(err)
	}
	if !e.serveUntil.Equal(now.Add(time.Second)) || e.freshUntil.After(e.serveUntil) {
		t.Fatalf("fresh=%v serve=%v", e.freshUntil, e.serveUntil)
	}
	zero := []byte(`{"object":"v","size":0,"expire_at":0}`)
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
	c, _ := newTestClient()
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
	c, _ := newTestClient()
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
	c, s := newTestClient()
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
	c, s := newTestClient()
	defer c.Close()
	key := c.namespacedKey("mixed-default")
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"object":"old","size":0,"expire_at":%d}`, time.Now().Add(-time.Second).UnixMilli())), expires: time.Now().Add(time.Minute)}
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
		err := c.GetObject(waitCtx, "mixed-default", &value, time.Minute, loader, GetPolicy(GetPolicyReloadOnExpiry))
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
		c, s := newTestClient()
		defer c.Close()
		s.fail = true
		var reports atomic.Int32
		c.options.OnError = func(context.Context, error) { reports.Add(1) }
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
		c, s := newTestClient()
		defer c.Close()
		s.failSet = true
		var reports atomic.Int32
		c.options.OnError = func(context.Context, error) { reports.Add(1) }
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

func TestLegacyProtoNullAndV1Reader(t *testing.T) {
	c, s := newTestClient()
	defer c.Close()
	key := c.namespacedKey("legacy-null")
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"object":null,"size":0,"expire_at":%d}`, time.Now().Add(time.Minute).UnixMilli())), expires: time.Now().Add(4 * time.Minute)}
	var got *structpb.Value
	if err := c.GetObject(context.Background(), "legacy-null", &got, time.Minute, func() (any, error) { return nil, errors.New("unexpected") }); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("legacy explicit null lost")
	}
	if _, ok := got.Kind.(*structpb.Value_NullValue); !ok {
		t.Fatalf("legacy value: %v", got)
	}
	var none *structpb.Value
	var dst *structpb.Value
	if err := c.GetObject(context.Background(), "new-nil", &dst, time.Minute, func() (any, error) { return none, nil }); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "new-nil")
	s.mu.Lock()
	body := append([]byte(nil), s.data[c.namespacedKey("new-nil")].data...)
	s.mu.Unlock()
	// v1's Item.UnmarshalJSON ignores the additional envelope field.
	legacy := &Item{Object: &structpb.Value{}}
	if err := json.Unmarshal(body, legacy); err != nil {
		t.Fatal(err)
	}
	if _, ok := legacy.Object.(*structpb.Value).Kind.(*structpb.Value_NullValue); !ok {
		t.Fatalf("v1-compatible null: %v", legacy.Object)
	}
}

func TestOutageRepeatedFreshnessWindows(t *testing.T) {
	c, s := newTestClient()
	defer c.Close()
	s.fail = true
	var count atomic.Int32
	load := func() (any, error) { return int(count.Add(1)), nil }
	var value int
	if err := c.GetObject(context.Background(), "outage", &value, time.Minute, load); err != nil {
		t.Fatal(err)
	}
	waitFill(c, "outage")
	for cycle := 0; cycle < 3; cycle++ {
		e := c.mem.get(c.namespacedKey("outage"))
		if e == nil {
			t.Fatal("missing local entry")
		}
		e.freshUntil = time.Now().Add(-time.Second)
		if err := c.GetObject(context.Background(), "outage", &value, time.Minute, load); err != nil {
			t.Fatal(err)
		}
		waitFill(c, "outage")
		for j := 0; j < 50; j++ {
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
	c, _ := newTestClient()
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

func (v *customValue) DeepCopy() interface{} { return &customValue{Value: v.Value} }
func TestCustomCopyAndEncodingFailure(t *testing.T) {
	c, _ := newTestClient()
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
	c, s := newTestClient()
	defer c.Close()
	key := c.namespacedKey("item")
	c.mem.set(key, &entry{value: "old", size: 3, freshUntil: time.Now().Add(-time.Second), serveUntil: time.Now().Add(time.Minute)})
	s.data[key] = fakeValue{data: []byte(fmt.Sprintf(`{"object":"new","size":0,"expire_at":%d}`, time.Now().Add(time.Minute).UnixMilli())), expires: time.Now().Add(4 * time.Minute)}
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
	c, s := newTestClient()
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
	c.options.RedisTTLFactor = 1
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
			c, s := newTestClient()
			defer c.Close()
			key := c.namespacedKey("k")
			s.data[key] = fakeValue{data: []byte("old")}
			c.mem.set(key, &entry{value: "old", size: 3})
			s.fail = !publishFailure
			s.failPublish = publishFailure
			ctx := context.WithValue(context.Background(), struct{}{}, "request")
			var reports int
			c.options.OnError = func(got context.Context, err error) {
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
	c, s := newTestClient()
	entered, release := make(chan struct{}), make(chan struct{})
	c.options.GetConn = func() redis.Conn { close(entered); <-release; return fakeConn{s} }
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
	c, _ := newTestClient()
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
	for i := 0; i < 2; i++ {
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
	c, _ := newTestClient()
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
			c, s := newTestClient()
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
	c, _ := newTestClient()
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
	c, _ := newTestClient()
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
	c, _ := newTestClient()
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
	c, s := newTestClient()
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
