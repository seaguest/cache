package cache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// fakeRedis answers GET, SET, DEL and PUBLISH from memory through a client hook.
type fakeRedis struct {
	mu               sync.Mutex
	data             map[string]string
	ttl              map[string]time.Duration
	failGet, failSet error
	gets, sets       int
	holdSet          chan struct{} // if set, SET waits for it
}

func (f *fakeRedis) DialHook(next redis.DialHook) redis.DialHook { return next }
func (f *fakeRedis) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		process := f.ProcessHook(nil)
		for _, cmd := range cmds {
			if err := process(ctx, cmd); err != nil {
				return err
			}
		}
		return nil
	}
}
func (f *fakeRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := ctx.Err(); err != nil {
			cmd.SetErr(err)
			return err
		}
		if cmd.Name() == "set" && f.holdSet != nil {
			<-f.holdSet
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		args := cmd.Args()
		key := args[1].(string)
		var err error
		switch cmd.Name() {
		case "get":
			f.gets++
			value, ok := f.data[key]
			switch {
			case f.failGet != nil:
				err = f.failGet
			case !ok:
				err = redis.Nil
			default:
				cmd.(*redis.StringCmd).SetVal(value)
			}
		case "set":
			f.sets++
			if err = f.failSet; err == nil {
				f.data[key] = string(args[2].([]byte))
				f.ttl[key] = 0
				if len(args) == 5 {
					f.ttl[key] = time.Duration(args[4].(int64)) * time.Second
				}
			}
		case "del":
			delete(f.data, key)
		case "publish":
		default:
			err = errors.New("unsupported " + cmd.Name())
		}
		cmd.SetErr(err)
		return err
	}
}

// staleRecord returns a stored record of value that is already stale.
func staleRecord(t *testing.T, value string) string {
	t.Helper()
	record, err := encode(value, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint64(record, 1)
	return string(record)
}

type errorLog struct {
	mu     sync.Mutex
	errors []error
}

func (l *errorLog) add(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, err)
}

func (l *errorLog) take() []error {
	l.mu.Lock()
	defer l.mu.Unlock()
	errs := l.errors
	l.errors = nil
	return errs
}

// newTestCache returns a cache that is not subscribed to invalidations.
func newTestCache(t testing.TB, opts ...Option) (*Cache, *fakeRedis, *errorLog) {
	fake := &fakeRedis{data: map[string]string{}, ttl: map[string]time.Duration{}}
	log := &errorLog{}
	return newPeer(t, fake, append([]Option{OnError(log.add)}, opts...)...), fake, log
}

// newPeer returns another cache on the same data.
func newPeer(t testing.TB, fake *fakeRedis, opts ...Option) *Cache {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(fake)
	return newCache(rdb, 1<<20, append([]Option{Namespace("test")}, opts...)...)
}

func value[T any](v T) func(context.Context) (T, error) {
	return func(context.Context) (T, error) { return v, nil }
}

func unexpected[T any](context.Context) (T, error) { panic("unexpected load") }

func mustGet[T any](t *testing.T, c *Cache, key string, load func(context.Context) (T, error), opts ...GetOption) T {
	t.Helper()
	got, err := c.Get(context.Background(), key, time.Minute, load, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// settle waits for the writes that Get does not wait for.
func settle(c *Cache) {
	for {
		c.mu.Lock()
		n := len(c.flights)
		c.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// mustStore is mustGet followed by the end of its write.
func mustStore[T any](t *testing.T, c *Cache, key string, load func(context.Context) (T, error), opts ...GetOption) T {
	t.Helper()
	got := mustGet(t, c, key, load, opts...)
	settle(c)
	return got
}

type sample struct {
	Name   string
	Values map[string][]int
}

func TestReadThroughAndIsolation(t *testing.T) {
	var reads []Source
	c, fake, _ := newTestCache(t, OnRead(func(_ string, source Source, _ bool) { reads = append(reads, source) }))
	load := value(&sample{Values: map[string][]int{"a": {1, 2}}})
	first := mustStore(t, c, "key", load)
	first.Values["a"][0] = 9
	second := mustGet(t, c, "key", unexpected[*sample])
	third := mustGet(t, newPeer(t, fake, OnRead(c.options.onRead)), "key", unexpected[*sample])
	if second.Values["a"][0] != 1 || third.Values["a"][0] != 1 {
		t.Fatalf("second=%+v third=%+v", second, third)
	}
	if !slices.Equal(reads, []Source{SourceLoader, SourceLocal, SourceRedis}) {
		t.Fatal(reads)
	}
	if fake.ttl["test:key"] != 4*time.Minute {
		t.Fatal(fake.ttl)
	}
}

func TestProtoAndNil(t *testing.T) {
	c, fake, _ := newTestCache(t)
	message, _ := structpb.NewStruct(map[string]any{"n": "original"})
	for name, want := range map[string]*structpb.Struct{"full": message, "empty": {}, "nil": nil} {
		mustStore(t, c, name, value(want))
		for _, from := range []*Cache{c, newPeer(t, fake)} {
			got := mustGet(t, from, name, unexpected[*structpb.Struct])
			if (got == nil) != (want == nil) || !proto.Equal(got, want) {
				t.Fatalf("%s: %v", name, got)
			}
		}
	}
	null := mustStore(t, c, "null", value(structpb.NewNullValue()))
	if _, ok := null.GetKind().(*structpb.Value_NullValue); !ok {
		t.Fatalf("explicit null: %v", null)
	}
	for range 2 {
		if got := mustStore(t, c, "nil-list", value([]string(nil))); got != nil {
			t.Fatal(got)
		}
		if got := mustStore(t, c, "empty-list", value([]string{})); got == nil {
			t.Fatal("empty list became nil")
		}
		if got := mustStore(t, c, "nil-pointer", value((*sample)(nil))); got != nil {
			t.Fatal(got)
		}
	}
}

func TestTTL(t *testing.T) {
	c, fake, _ := newTestCache(t)
	for _, ttl := range []time.Duration{-time.Second, time.Millisecond, 1 << 62} {
		if _, err := c.Get(context.Background(), "k", ttl, unexpected[int]); !errors.Is(err, ErrInvalidTTL) {
			t.Fatal(ttl, err)
		}
	}
	if _, err := c.Get(context.Background(), "k", 0, value(1)); err != nil {
		t.Fatal(err)
	}
	settle(c)
	if fake.ttl["test:k"] != 0 || !strings.HasPrefix(fake.data["test:k"], "\x00\x00\x00\x00\x00\x00\x00\x00") {
		t.Fatalf("%v %q", fake.ttl, fake.data["test:k"])
	}
}

func TestStaleRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stale atomic.Int32
		c, fake, _ := newTestCache(t, OnRead(func(_ string, _ Source, s bool) {
			if s {
				stale.Add(1)
			}
		}))
		fake.data["test:k"] = staleRecord(t, "old")
		var loads atomic.Int32
		release := make(chan struct{})
		load := func(context.Context) (string, error) { loads.Add(1); <-release; return "new", nil }
		for range 3 {
			if got := mustGet(t, c, "k", load); got != "old" {
				t.Fatal(got)
			}
		}
		strict := make(chan string)
		go func() { strict <- mustGet(t, c, "k", load, AllowStale(false)) }()
		synctest.Wait()
		close(release)
		if got := <-strict; got != "new" {
			t.Fatal(got)
		}
		synctest.Wait()
		if got := mustGet(t, c, "k", unexpected[string]); got != "new" || loads.Load() != 1 || stale.Load() != 3 {
			t.Fatal(got, loads.Load(), stale.Load())
		}
	})
}

// A record that is stale locally is served without a round trip, and is not
// loaded again if another process has already refreshed it.
func TestStaleLocalRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, fake, _ := newTestCache(t)
		get := func(c *Cache, want string, load func(context.Context) (string, error)) {
			t.Helper()
			got, err := c.Get(context.Background(), "k", time.Second, load)
			if err != nil || got != want {
				t.Fatal(got, err)
			}
			synctest.Wait()
		}
		other := newPeer(t, fake)
		get(c, "old", value("old"))
		time.Sleep(2 * time.Second)
		get(other, "old", value("new")) // refreshes Redis
		gets := fake.gets
		get(c, "old", unexpected[string])
		if fake.gets != gets+1 { // the read of the flight, none of the caller
			t.Fatal(fake.gets - gets)
		}
		get(c, "new", unexpected[string])
	})
}

// A caller that finds no flight takes a fresh local record, which a flight that
// ended after the caller's read left there.
func TestJoinAfterFlightEnded(t *testing.T) {
	c, _, _ := newTestCache(t)
	mustStore(t, c, "k", value("v"))
	f := c.join(context.Background(), "test:k", time.Minute, unexpected[string], true, false)
	<-f.done
	if f.source != SourceLocal || len(c.flights) != 0 {
		t.Fatal(f.source, len(c.flights))
	}
}

func TestOneLoadPerKeyDetachedFromCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, fake, log := newTestCache(t, LoadTimeout(time.Minute))
		type contextKey struct{}
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), contextKey{}, "kept"))
		var loads atomic.Int32
		release := make(chan struct{})
		load := func(ctx context.Context) (string, error) {
			loads.Add(1)
			<-release
			if _, ok := ctx.Deadline(); !ok || ctx.Value(contextKey{}) != "kept" {
				return "", errors.New("wrong load context")
			}
			return "v", ctx.Err()
		}
		first := make(chan error)
		go func() {
			_, err := c.Get(ctx, "k", time.Minute, load)
			first <- err
		}()
		synctest.Wait()
		results := make(chan string)
		for range 4 {
			go func() { results <- mustGet(t, c, "k", unexpected[string]) }()
		}
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(release)
		for range 4 {
			if got := <-results; got != "v" {
				t.Fatal(got)
			}
		}
		synctest.Wait() // for the write
		if loads.Load() != 1 || fake.sets != 1 || len(log.take()) != 0 {
			t.Fatal(loads.Load(), fake.sets)
		}
		_, err := c.Get(context.Background(), "slow", time.Minute, func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) || len(log.take()) != 1 {
			t.Fatal(err)
		}
	})
}

// A caller has its value before the write ends, and one that arrives meanwhile
// joins the flight instead of loading.
func TestValueBeforeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, fake, _ := newTestCache(t)
		fake.holdSet = make(chan struct{})
		if got := mustGet(t, c, "k", value("v")); got != "v" {
			t.Fatal(got)
		}
		if got := mustGet(t, c, "k", unexpected[string]); got != "v" || fake.sets != 0 {
			t.Fatal(got, fake.sets)
		}
		// Not served locally, so it joins.
		if got := mustGet(t, c, "k", unexpected[string], AllowStale(false)); got != "v" || fake.gets != 2 {
			t.Fatal(got, fake.gets)
		}
		close(fake.holdSet)
		synctest.Wait()
		if fake.sets != 1 || len(c.flights) != 0 {
			t.Fatal(fake.sets, len(c.flights))
		}
	})
}

func TestErrors(t *testing.T) {
	down := errors.New("down")
	c, fake, log := newTestCache(t)
	expect := func(n int, cause error) {
		t.Helper()
		errs := log.take()
		if len(errs) != n || n > 0 && cause != nil && !errors.Is(errs[0], cause) {
			t.Fatal(errs)
		}
	}
	// A failed load is returned, reported once and not cached.
	_, err := c.Get(context.Background(), "k", time.Minute, func(context.Context) (string, error) { return "", down })
	if !errors.Is(err, down) || fake.sets != 0 {
		t.Fatal(err, fake.sets)
	}
	expect(1, down)
	_, err = c.Get(context.Background(), "k", time.Minute, func(context.Context) (string, error) { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatal(err)
	}
	expect(1, nil)
	// A failed write still returns the value.
	fake.failSet = down
	if got := mustStore(t, c, "k", value("v")); got != "v" {
		t.Fatal(got)
	}
	expect(1, down)
	fake.failSet = nil
	// A failed read is a miss.
	c.local.clear()
	fake.failGet = down
	if got := mustStore(t, c, "k", value("v")); got != "v" {
		t.Fatal(got)
	}
	expect(1, down)
	fake.failGet = nil
	// So is a corrupt record, which is overwritten.
	for _, corrupt := range []string{"short", "\x00\x00\x00\x00\x00\x00\x00\x00{"} {
		c.local.clear()
		fake.data["test:k"] = corrupt
		if got := mustStore(t, c, "k", value("reloaded")); got != "reloaded" {
			t.Fatal(got)
		}
		expect(1, nil)
		mustGet(t, c, "k", unexpected[string])
		expect(0, nil)
	}
}

func TestDelete(t *testing.T) {
	c, fake, _ := newTestCache(t)
	mustStore(t, c, "k", value(1))
	if err := c.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if got := mustStore(t, c, "k", value(2)); got != 2 {
		t.Fatal(got)
	}
	// AllowStale(false) skips the local tier.
	delete(fake.data, "test:k")
	if got := mustGet(t, c, "k", unexpected[int]); got != 2 {
		t.Fatal(got)
	}
	if got := mustStore(t, c, "k", value(3), AllowStale(false)); got != 3 {
		t.Fatal(got)
	}
}

// Delete is visible at once also while the write of the deleted value is pending.
func TestDeleteDuringWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, fake, _ := newTestCache(t)
		fake.holdSet = make(chan struct{})
		mustGet(t, c, "k", value(1))
		synctest.Wait()
		if err := c.Delete(context.Background(), "k"); err != nil {
			t.Fatal(err)
		}
		if got := mustGet(t, c, "k", value(2)); got != 2 {
			t.Fatal(got)
		}
		close(fake.holdSet)
		synctest.Wait()
		if len(c.flights) != 0 {
			t.Fatal(c.flights)
		}
	})
}

func TestDisabled(t *testing.T) {
	d, fake, _ := newTestCache(t, Disabled(true))
	for i := range 2 {
		if got := mustGet(t, d, "k", value(i)); got != i {
			t.Fatal(got)
		}
	}
	if fake.gets != 0 || fake.sets != 0 {
		t.Fatal(fake.gets, fake.sets)
	}
}

func TestLocalLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, _ := newTestCache(t)
		// With the default factor a record is stale for three more TTLs.
		for _, test := range []struct {
			ttl, local time.Duration
		}{{0, time.Minute}, {time.Hour, time.Minute}, {time.Second, 4 * time.Second}} {
			record, err := encode("v", test.ttl)
			if err != nil {
				t.Fatal(err)
			}
			c.keep("test:k", record, test.ttl)
			time.Sleep(test.local - time.Millisecond)
			if c.local.get("test:k") == nil {
				t.Fatal(test, "gone early")
			}
			time.Sleep(time.Millisecond)
			if c.local.get("test:k") != nil || len(c.LocalStats()) != 0 {
				t.Fatal(test, "still local")
			}
		}
	})
}

func TestLocalSize(t *testing.T) {
	record, err := encode("v", 0)
	if err != nil {
		t.Fatal(err)
	}
	one := cost("p:0", record)
	later := time.Now().Add(time.Hour)
	l := newLocal(3 * one)
	for i := range 3 {
		l.set(fmt.Sprint("p:", i), record, later)
	}
	l.get("p:1")
	for i := 3; i < 5; i++ {
		l.set(fmt.Sprint("p:", i), record, later)
		if l.bytes != 3*one || len(l.items) != 3 {
			t.Fatal(l.bytes, len(l.items))
		}
		l.get("p:1")
	}
	if l.get("p:1") == nil {
		t.Fatal("evicted the entry in use")
	}
	if entries := l.entries("p:"); len(entries) != 3 || entries[0].Bytes != one || len(entries[0].Key) != 1 {
		t.Fatal(entries)
	}
	l.set("p:1", make([]byte, 3*one), later)
	if l.get("p:1") != nil || l.bytes != 2*one {
		t.Fatal("kept an entry above the limit", l.bytes)
	}
	l.delete("p:4")
	l.clear()
	if l.bytes != 0 || len(l.items) != 0 {
		t.Fatal(l.bytes)
	}
}
