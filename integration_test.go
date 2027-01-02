//go:build integration

package cache

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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

// integrationCache returns a cache on its own client with client-side caching.
func integrationCache(t *testing.T) (*Cache, *redis.Client) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{
		Network:               "unix",
		Addr:                  integrationSocket,
		Protocol:              3,
		ClientSideCacheConfig: &redis.ClientSideCacheConfig{MaxMemoryBytes: 16 << 20},
	})
	t.Cleanup(func() { _ = rdb.Close() })
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	return New(rdb, OnError(func(err error) { t.Error(err) })), rdb
}

// eventually waits for an invalidation to reach a client.
func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
	}
}

func TestIntegrationDeleteInvalidatesOtherClient(t *testing.T) {
	first, _ := integrationCache(t)
	second, rdb := integrationCache(t)
	ctx := context.Background()
	var source atomic.Value
	source.Store("old")
	load := func(context.Context) (string, error) { return source.Load().(string), nil }
	mustGet(t, first, "k", load)
	mustGet(t, second, "k", load)
	hits := rdb.CSCStats().Hits
	if got := mustGet(t, second, "k", load); got != "old" || rdb.CSCStats().Hits != hits+1 {
		t.Fatalf("not served client-side: %q %+v", got, rdb.CSCStats())
	}
	source.Store("new")
	if err := first.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return mustGet(t, second, "k", load) == "new" })
}

func TestIntegrationAllowStaleFalseReadsRedis(t *testing.T) {
	c, _ := integrationCache(t)
	other, _ := integrationCache(t)
	mustGet(t, c, "k", value(1))
	mustGet(t, c, "k", value(1))
	if err := other.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, c, "k", value(2), AllowStale(false)); got != 2 {
		t.Fatal(got)
	}
}

// Concurrent readers see the old nil or stale reply in the client-side cache for
// a moment after a load has written its value. That must not load again.
func TestIntegrationOneLoadPerKey(t *testing.T) {
	c, rdb := integrationCache(t)
	for round := range 50 {
		key := fmt.Sprint("k", round)
		if round%2 == 1 {
			if err := rdb.Set(context.Background(), c.redisKey(key), staleRecord(t, "old"), 0).Err(); err != nil {
				t.Fatal(err)
			}
		}
		var loads atomic.Int32
		load := func(context.Context) (string, error) {
			loads.Add(1)
			time.Sleep(2 * time.Millisecond)
			return "new", nil
		}
		var readers sync.WaitGroup
		for range 16 {
			readers.Go(func() {
				for end := time.Now().Add(20 * time.Millisecond); time.Now().Before(end); {
					if _, err := c.Get(context.Background(), key, time.Minute, load); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		readers.Wait()
		if got := loads.Load(); got != 1 {
			t.Fatalf("round %d: %d loads", round, got)
		}
	}
}
