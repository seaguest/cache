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

// integrationCache returns a subscribed cache on its own client.
func integrationCache(t *testing.T) *Cache {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Network: "unix", Addr: integrationSocket})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := context.Background()
	if err := rdb.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	c := New(rdb, 1<<20, OnError(func(err error) { t.Error(err) }))
	t.Cleanup(func() {
		settle(c) // before rdb closes
		_ = c.Close()
	})
	// Wait for the subscription, which clears the local tier.
	record, err := encode("probe", 0)
	if err != nil {
		t.Fatal(err)
	}
	c.keep("default:probe", record, 0)
	eventually(t, func() bool {
		return rdb.Publish(ctx, c.channel(), "default:probe").Err() == nil && len(c.LocalStats()) == 0
	})
	return c
}

// eventually waits for a message to arrive.
func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
	}
}

func TestIntegrationDeleteInvalidatesOtherProcess(t *testing.T) {
	first, second := integrationCache(t), integrationCache(t)
	var source atomic.Value
	source.Store("old")
	load := func(context.Context) (string, error) { return source.Load().(string), nil }
	mustStore(t, first, "k", load)
	mustStore(t, second, "k", load)
	if len(second.LocalStats()) != 1 {
		t.Fatal(second.LocalStats())
	}
	source.Store("new")
	if err := first.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if len(first.LocalStats()) != 0 {
		t.Fatal("still local where deleted")
	}
	eventually(t, func() bool { return len(second.LocalStats()) == 0 })
	if got := mustStore(t, second, "k", load); got != "new" {
		t.Fatal(got)
	}
}

// A lost connection is replaced, and the new subscription clears the local tier.
func TestIntegrationResubscribeClearsLocal(t *testing.T) {
	c := integrationCache(t)
	mustStore(t, c, "k", value(1))
	if len(c.LocalStats()) != 1 {
		t.Fatal(c.LocalStats())
	}
	if err := c.rdb.ClientKillByFilter(context.Background(), "TYPE", "pubsub").Err(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return len(c.LocalStats()) == 0 })
}

// Loads of one key never overlap. There may be more than one: a caller that
// read just before a flight ended loads again.
func TestIntegrationConcurrentReadersNeverLoadAtOnce(t *testing.T) {
	c := integrationCache(t)
	for round := range 50 {
		key := fmt.Sprint("k", round)
		if round%2 == 1 {
			if err := c.rdb.Set(context.Background(), c.redisKey(key), staleRecord(t, "old"), 0).Err(); err != nil {
				t.Fatal(err)
			}
		}
		var loads, running atomic.Int32
		load := func(context.Context) (string, error) {
			loads.Add(1)
			if running.Add(1) != 1 {
				t.Errorf("round %d: concurrent loads", round)
			}
			time.Sleep(2 * time.Millisecond)
			running.Add(-1)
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
		settle(c)
		if loads.Load() == 0 {
			t.Fatalf("round %d: no load", round)
		}
	}
}
