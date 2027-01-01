# cache

A Go read-through cache with bounded process-local storage and a shared Redis tier. Each `GetObject` call supplies its loader; one client can cache different types. The public interface and existing options remain compatible with v1.

```go
// pool is an application-owned Redis connection pool.
c := cache.New(cache.GetConn(pool.Get))
defer cache.Close(c)
```

```go
key := productKey(shopID, productID) // Include tenant, resource and schema version.
var product Product
err := c.GetObject(ctx, key, &product, 5*time.Minute, func() (any, error) {
    loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
    defer cancel()
    return products.Find(loadCtx, shopID, productID)
})
```

The application defines `productKey` and `products.Find`. A key must identify one format, one result and interchangeable loaders. A loader can run after its initiating request returns; it must not capture a transaction or mutable object whose lifetime has ended. Loaders should be read-only and tolerate duplicate calls across processes. An incompatible value schema requires a new key version: old records may fail decoding or lose fields.

After a committed source update, call `c.Delete(ctx, key)`. A delete error can mean Redis deletion succeeded but publishing failed; do not repeat the source transaction on that basis. `Disabled(true)` bypasses cache reads but `Delete` still invalidates shared data. `Close` stops cache-owned work without closing the application's pool. A user loader or connection callback that blocks indefinitely cannot be forcibly stopped.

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

Reserve pool capacity for the subscription. `Wait: false` makes pool exhaustion visible to the cache. With `Wait: true`, `pool.Get` can block independently of a caller's context; a caller may stop waiting, but the shared operation cannot interrupt that callback.

## Semantics

Reads check L1, Redis and then the loader. Concurrent same-key reads within one client share a load. Each caller receives an independent value; a canceled waiter does not modify its destination later. Pass a non-nil pointer as destination. Source values must be assignable using v1's pointer/value rules and serializable as JSON or ProtoJSON. A successful `nil` result resets the destination to its zero value; non-nil empty collections remain empty. L1 stores deep-copied snapshots. Values must support a lossless deep copy; types with private fields should implement `DeepCopy() interface{}`, as supported by `github.com/seaguest/deepcopy`. Corrupt Redis records are reported and reloaded. Errors from the loader are never cached.

TTL must be zero or a non-negative whole number of seconds whose retention calculation does not overflow. An entry's TTL is fixed by the load that wrote it; changing TTL or read policy does not create another entry or extend an existing one. The default `GetPolicyReturnExpired` returns usable stale values while one refresh runs; `GetPolicy(GetPolicyReloadOnExpiry)` waits for fresh data. The Redis retention period is `RedisTTLFactor` times TTL (default 4); stale data is not returned after that retention deadline. Factor 1 disables the stale window. With zero TTL Redis does not expire the record, while L1 rechecks Redis after at most one minute.

Redis errors are reported to `OnError`, or to the default logger if no callback is supplied. L1 remains usable within its own deadline during an outage; successful loads can populate L1 when Redis is unavailable. Pub/Sub is best effort, so a disconnected instance may serve stale data within the allowed window. On subscription confirmation the client clears L1 and detaches earlier loads. This cache is not suitable for authorization, quotas, or other decisions requiring immediate revocation.

The cache needs a standalone Redis primary (or Sentinel-managed primary), Redis **6.2 or newer** for `SET PXAT`, and permission for `GET`, `PTTL`, `SET`, `DEL`, `EVAL`, `PUBLISH`, `SUBSCRIBE`, `UNSUBSCRIBE`, `PUNSUBSCRIBE`, `PING`, `ECHO`, and `TIME`. Redis Cluster is not supported. The application must not share a key between incompatible value formats.

`Separator` defaults to `#` and affects metric grouping only. `OnMetric` keeps the v1 callback and metric names; keys passed to that callback are application-provided. Callbacks may run concurrently and should return promptly. `DebugLog(true)` enables debug events without logging complete keys or values.

## Wire compatibility

Data uses the v1 `namespace:key`, delete channel and `object`, `size`, `expire_at` fields. New records add an optional private `value_nil` field only when needed to distinguish a nil value from a ProtoJSON explicit null; v1 ignores unknown fields. Older `object:null` records cannot distinguish these cases; reads use the target's ProtoJSON semantics. A v1 reader ignores the new field and may interpret an ambiguous nil as an explicit ProtoJSON null. Rolling versions together cannot prevent old writers from refilling deleted data: drain old writers before relying on the new fill protection. Validate mixed-version migration with the application's own data before release.

## Tests

`go test -count=1 ./...` and `go vet ./...` run without Redis. Integration tests require `redis-server` in `PATH`. They start and stop an isolated instance with a private Unix socket, a temporary data directory, port 0 and persistence disabled. They never connect to an existing server.

```sh
go test -tags=integration -race -count=1 ./...
```

## Benchmark comparison

`BenchmarkL1` covers 1 KiB and 10 KiB nested Go and Protobuf values. Run five samples on the same machine, Go version and concurrency, comparing medians of ns/op and B/op. The v1 fixture is `testdata/v1_benchmark_test.go`; place a copy alongside the v1.2.2 commit `e21588c21218b6b75987fc39de05b6b3a94c8844`, then run it with only that version's production files explicitly listed to avoid its broken legacy test entry:

```sh
go test -run '^$' -bench '^BenchmarkL1$' -benchmem -benchtime=200ms -count=5 \
  cache.go mem_cache.go redis_cache.go item.go encoding.go option.go metrics.go v1_benchmark_test.go
# In this repository:
go test -run '^$' -bench '^BenchmarkL1$' -benchmem -benchtime=200ms -count=5 ./...
```

The integration benchmark includes an isolated Redis hit, an eight-caller cold burst using the in-memory test double, and immediate simulated Redis failure. It reports Redis operations and source loads alongside timing and allocations:

```sh
go test -tags=integration -run '^$' -bench '^Benchmark(L1|ColdBatch|Fault|Timeout|RedisHit)$' -benchmem -benchtime=200ms -count=5 ./...
```

The timeout benchmark uses a test double that waits for the configured Redis command deadline. These measurements do not establish production capacity. See [DESIGN.md](DESIGN.md) for failure and invalidation boundaries.
