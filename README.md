# cache

A Go read-through cache with bounded process-local storage and a shared Redis tier. Each `GetObject` call supplies its loader. The v1 interface and existing options remain compatible.

```go
// pool is an application-owned Redis connection pool.
c := cache.New(cache.GetConn(pool.Get))
defer cache.Close(c)

key := productKey(shopID, productID)
var product Product
err := c.GetObject(ctx, key, &product, 5*time.Minute, func() (any, error) {
    loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
    defer cancel()
    return products.Find(loadCtx, shopID, productID)
})

```

After the source transaction commits, invalidate the cached value.

```go
err := c.Delete(ctx, key)
```

The application defines `productKey` and `products.Find`. Include tenant, resource and schema version in each key. A key must identify one format, one result and interchangeable loaders. Change the key version for an incompatible schema.

A loader can run after its initiating request returns. Give it an independent timeout as shown above and avoid capturing a transaction or mutable object whose lifetime may end. Loaders should be read-only and tolerate duplicate calls across processes.

## Connection pool

```go
pool := &redis.Pool{
    MaxIdle: 8, MaxActive: 32, Wait: false,
    Dial: func() (redis.Conn, error) {
        return redis.Dial("tcp", "127.0.0.1:6379",
            redis.DialConnectTimeout(time.Second),
            redis.DialReadTimeout(time.Second),
            redis.DialWriteTimeout(time.Second))
    },
}
c := cache.New(cache.GetConn(pool.Get))
defer cache.Close(c)
// The application owns and closes pool, after closing the cache.
```

Reserve pool capacity for the subscription. `Wait: false` makes pool exhaustion visible to the cache. With `Wait: true`, `pool.Get` can block independently of a caller's context. A caller may stop waiting, but the shared operation cannot interrupt that callback.

## Read behavior

| Situation | Behavior |
| --- | --- |
| Fresh local value | Return a copy without contacting Redis. |
| Fresh Redis value | Copy it into local storage and return it. |
| Usable stale value with default policy | Return stale data and refresh it in the background. |
| Stale value with `GetPolicyReloadOnExpiry` | Wait for a fresh value or a loader error. |
| Miss | Read Redis, run the loader when needed and fill the cache. |
| Redis failure | Report the error and use the loader. A successful load can populate local storage. |

Concurrent same-key reads within one client share a load. Each caller receives an independent value. Canceling a waiter does not cancel shared work or modify that caller's destination later. Pass a non-nil pointer as destination. Loader errors are not cached. Corrupt Redis records are reported and reloaded.

## Values and expiration

Ordinary structs use JSON for Redis and `github.com/seaguest/deepcopy` for local snapshots. Protobuf messages use ProtoJSON and `proto.Clone`. Values must be serializable and support lossless copying. Types with private fields should implement `DeepCopy() any` for local copies. If those fields affect the cached value, they must also survive a JSON round trip. A successful `nil` result resets the destination to its zero value. Non-nil empty collections remain empty.

TTL must be zero or a non-negative whole number of seconds whose retention calculation does not overflow. The load that writes an entry fixes its TTL. Changing TTL or read policy does not extend that entry. Redis retention is `RedisTTLFactor` times TTL, with a default factor of 4. Stale data is not returned after the retention deadline. Factor 1 disables the stale window. With zero TTL Redis retains the record indefinitely and L1 rechecks Redis after at most one minute.

## Failures and operations

Redis errors go to `OnError`, or to the default logger when no callback is supplied. L1 remains usable within its deadline during an outage. Pub/Sub is best effort. A disconnected instance may serve stale data within the allowed window. Subscription confirmation clears L1 and detaches earlier loads. This cache is unsuitable for authorization, quotas or other decisions requiring immediate revocation.

Call `Delete` after the source update commits. A delete error can mean Redis deletion succeeded but publishing failed. Do not repeat the source transaction on that basis. `Disabled(true)` bypasses cache reads while `Delete` still invalidates shared data. `Close` stops cache-owned work without closing the application pool. A user loader or connection callback that blocks indefinitely cannot be forcibly stopped.

Use Redis **6.2 or newer** with a standalone or Sentinel-managed primary. The required commands are `GET`, `PTTL`, `SET`, `DEL`, `EVAL`, `PUBLISH`, `SUBSCRIBE`, `UNSUBSCRIBE`, `PUNSUBSCRIBE`, `PING`, `ECHO` and `TIME`. Redis Cluster is not supported.

`Separator` defaults to `#` and affects metric grouping only. `OnMetric` keeps the v1 callback and metric names. Keys passed to that callback are application-provided. Callbacks may run concurrently and should return promptly. `DebugLog(true)` enables debug events without logging complete keys or values.

## Wire compatibility

The wire format keeps the v1 `namespace:key`, delete channel and `object`, `size` and `expire_at` fields. New records add an optional private `value_nil` field only when needed to distinguish a nil value from a ProtoJSON explicit null. V1 ignores unknown fields.

Older `object:null` records cannot distinguish these cases. Reads use the target's ProtoJSON semantics. A v1 reader ignores the new field and may interpret an ambiguous nil as an explicit ProtoJSON null. Old writers can refill deleted data during a mixed-version rollout. Drain old writers before relying on the new fill protection and validate migration with the application's data.

## Tests

`go test -count=1 ./...` and `go vet ./...` run without Redis. Integration tests require `redis-server` in `PATH`. They start and stop an isolated instance with a private Unix socket, a temporary data directory, port 0 and persistence disabled. They never connect to an existing server.

```sh
go test -tags=integration -race -count=1 ./...
```

## Benchmark comparison

`BenchmarkL1` covers 1 KiB and 10 KiB nested Go and Protobuf values. Run five samples on the same machine, Go version and concurrency, comparing medians of ns/op and B/op. The v1 fixture is `testdata/v1_benchmark_test.go`. Place a copy alongside the v1.2.2 commit `e21588c21218b6b75987fc39de05b6b3a94c8844`, then run it with only that version's production files explicitly listed to avoid its broken legacy test entry.

```sh
go test -run '^$' -bench '^BenchmarkL1$' -benchmem -benchtime=200ms -count=5 \
  cache.go mem_cache.go redis_cache.go item.go encoding.go option.go metrics.go v1_benchmark_test.go
# In this repository
go test -run '^$' -bench '^BenchmarkL1$' -benchmem -benchtime=200ms -count=5 ./...
```

The integration benchmark includes an isolated Redis hit, an eight-caller cold burst using the in-memory test double, and immediate simulated Redis failure. It reports Redis operations and source loads alongside timing and allocations.

```sh
go test -tags=integration -run '^$' -bench '^Benchmark(L1|ColdBatch|Fault|Timeout|RedisHit)$' -benchmem -benchtime=200ms -count=5 ./...
```

The timeout benchmark uses a test double that waits for the configured Redis command deadline. These measurements do not establish production capacity. See [DESIGN.md](DESIGN.md) for failure and invalidation boundaries.
