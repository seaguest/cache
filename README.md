# cache

A Go read-through cache with bounded process-local storage and a shared Redis tier. Go 1.27 or newer is required. Each `GetObject` call supplies its loader.

```go
// rdb is an application-owned *redis.Client.
c := cache.New(rdb)
defer c.Close()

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
rdb := redis.NewClient(&redis.Options{
    Addr: "127.0.0.1:6379",
    ContextTimeoutEnabled: true,
    DialTimeout: 100 * time.Millisecond,
    DialerRetries: 1,
    PoolTimeout: 100 * time.Millisecond,
    MaxRetries: -1, // disable retries for predictable fallback
})
defer rdb.Close()
c := cache.New(rdb)
defer c.Close()
```

The application controls connection pool sizing and dial behavior.

## Read behavior

| Situation | Behavior |
| --- | --- |
| Fresh local value | Return a copy without contacting Redis. |
| Fresh Redis value | Copy it into local storage and return it. |
| Usable stale value with default policy | Return stale data and refresh it in the background. |
| Stale value with `AllowStale(false)` | Wait for a fresh value or a loader error. |
| Miss | Read Redis, run the loader when needed and fill the cache. |
| Redis failure | Report the error and use the loader. A successful load can populate local storage. |

Use `AllowStale(false)` on a client to wait for fresh values by default, or on one read to override the client setting.

```go
err := c.GetObject(ctx, key, &product, 5*time.Minute, loadProduct, cache.AllowStale(false))
```

Concurrent same-key reads within one client share a load. Each caller receives an independent value. Canceling a waiter does not cancel shared work or modify that caller's destination later. Pass a non-nil pointer as destination. Loader errors are not cached. Corrupt Redis records are reported and reloaded.

The cache never closes the supplied client. With `ContextTimeoutEnabled` enabled, it uses the supplied client directly, preserving its hooks and shorter socket timeouts. Otherwise it uses a shared-pool timeout clone to limit each socket read and write to at most 100 ms; the clone retains hooks registered before `New`. Read and claim share a 100 ms context budget; enable `ContextTimeoutEnabled` to apply the remaining context deadline to socket I/O. Pool acquisition, dial timeout, retry count and retry backoff are controlled by the application client; default retries and dial behavior can exceed 100 ms. For predictable fallback, configure those values explicitly as above. Redis commands can be retried if the client enables retries; `Delete` can have succeeded even if its final result is an error.

## Values and expiration

Ordinary values use JSON for Redis, and local storage keeps the value decoded from that same JSON, so the first read, a local hit and a Redis hit return the same content. Each local hit returns a `github.com/seaguest/deepcopy` copy without JSON work. Protobuf messages use ProtoJSON and `proto.Clone`. Only what survives a JSON round trip is cached, from the first read on:

- A value that encodes but cannot be decoded, such as one with a non-nil interface field that has methods, returns an error and is not cached.
- Fields tagged `json:"-"` and unexported fields that JSON omits are reset, also in types that implement `DeepCopy() any`. Values held in `any` take their JSON types, so numbers become `float64` and can lose precision.
- Any private slice, map or pointer that a custom `UnmarshalJSON` fills is shared by all callers that hit the same local entry, even if `UnmarshalJSON` allocates it freshly. A type whose code changes such data in place, including through its own methods, must implement `DeepCopy() any`. Give it a value receiver: `deepcopy` calls a pointer-receiver method only on addressable values, so a value cached by value would not use it. Types that `deepcopy` handles itself, such as `big.Int`, are not affected.

A successful `nil` result resets the destination to its zero value. A Protobuf explicit null remains distinct from a nil message. Non-nil empty collections remain empty.

TTL must be zero or a non-negative whole number of seconds whose retention calculation does not overflow. The load that writes an entry fixes its TTL. Changing TTL or read policy does not extend that entry. Redis retention is `RedisTTLFactor` times TTL, with a default factor of 4. Stale data is not returned after the retention deadline. Factor 1 disables the stale window. With zero TTL Redis retains the record indefinitely and L1 rechecks Redis after at most one minute.

## Failures and operations

Redis errors go to `OnError`, or to the default logger when no callback is supplied. L1 remains usable within its deadline during an outage. Pub/Sub is best effort. A disconnected instance may serve stale data within the allowed window. Subscription confirmation clears L1 and detaches earlier loads. This cache is unsuitable for authorization, quotas or other decisions requiring immediate revocation.

Call `Delete` after the source update commits. A delete error can mean Redis deletion succeeded but publishing failed. Do not repeat the source transaction on that basis. `Disabled(true)` bypasses cache reads while `Delete` still invalidates shared data. `Close` stops cache-owned work without closing the application pool. A user loader that blocks indefinitely cannot be forcibly stopped.

Use Redis **6.2 or newer** with a standalone or Sentinel-managed primary. The required commands are `GET`, `PTTL`, `SET`, `DEL`, `EVAL`, `PUBLISH`, `SUBSCRIBE`, `UNSUBSCRIBE`, `PING` and `TIME`. Redis Cluster is not supported.

`Separator` defaults to `#` and affects metric grouping only. `OnMetric` receives cache event names and durations. Keys passed to that callback are application-provided. Callbacks may run concurrently and should return promptly. `DebugLog(true)` enables debug events without logging complete keys or values.

## Tests

`go test -count=1 ./...` and `go vet ./...` run without Redis. Integration tests require `redis-server` in `PATH`. They start and stop an isolated instance with a private Unix socket, a temporary data directory, port 0 and persistence disabled. They never connect to an existing server.

```sh
go test -tags=integration -race -count=1 ./...
```

## Benchmarks

`BenchmarkL1` measures cached reads of 1 KiB and 10 KiB nested Go and Protobuf values. `BenchmarkL1Parallel` measures concurrent strict reads with metrics enabled. `BenchmarkEncodeRecord` measures encoding nested Go values. The integration benchmarks also measure Redis hits, cold bursts, simulated failures and timeouts. They report Redis operations and source loads alongside timing and allocations.

```sh
go test -tags=integration -run '^$' -bench '^Benchmark(L1|L1Parallel|EncodeRecord|ColdBatch|Fault|Timeout|RedisHit)$' -benchmem -benchtime=200ms -count=5 ./...
```

These measurements do not establish production capacity. See [DESIGN.md](DESIGN.md) for failure and invalidation boundaries.
