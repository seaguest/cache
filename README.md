# cache

A Go read-through cache with bounded process-local storage and a shared Redis tier. Go 1.27 or newer is required. Each `Get` call supplies its loader, and the loader's result type is the type returned.

```go
// rdb is an application-owned *redis.Client.
c := cache.New(rdb, 64<<20) // about 64 MiB of local storage, see Local memory
defer c.Close()

key := productKey(shopID, productID)
product, err := c.Get(ctx, key, 5*time.Minute, func(ctx context.Context) (*Product, error) {
    return products.Find(ctx, shopID, productID)
})
```

After the source transaction commits, invalidate the cached value.

```go
err := c.Delete(ctx, key)
```

**`Delete` does not fence loads.** A load that read the source before the update, and is still running or writing when `Delete` is called, can write the old value back, in any process including this one. A `Get` that follows `Delete` can also join such a load and receive the old value. The old value then stays fresh for up to the TTL and, with the default `AllowStale`, can be returned stale until the retention ends. With TTL 0 it stays until the next `Delete` or overwrite.

The application defines `productKey` and `products.Find`. Include tenant, resource and schema version in each key. A key must identify one format, one result and interchangeable loaders. Change the key version for an incompatible schema.

The loader's context keeps the values of the caller that started the load but not its cancellation, because the load is shared and can continue after that caller returns. It is canceled after `LoadTimeout` (10 seconds by default) and by `Close`. Avoid capturing a transaction or mutable object whose lifetime may end. Loaders should be read-only and tolerate duplicate calls across processes.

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
c := cache.New(rdb, 64<<20)
defer c.Close()
```

The application controls connection pool sizing and dial behavior. `Delete` uses a pipeline, which go-redis by default runs on a separate pool sized by `PipelinePoolSize`, in addition to `PoolSize`.

## Read behavior

| Situation | Behavior |
| --- | --- |
| Fresh local value | Return a copy without contacting Redis. |
| Fresh Redis value | Copy it into local storage and return it. |
| Usable stale value with default policy | Return stale data and refresh it in the background. |
| Stale value with `AllowStale(false)` | Wait for a fresh value or a loader error. |
| Miss | Read Redis, run the loader and write the cache. |
| Redis failure | Report the error and use the loader. A successful load can populate local storage. |

Use `AllowStale(false)` on a read that must wait for a fresh value.

```go
product, err := c.Get(ctx, key, 5*time.Minute, loadProduct, cache.AllowStale(false))
```

Concurrent same-key reads of one type within one `Cache` share a load. Each caller owns its result. Canceling a waiter does not cancel shared work. Loader errors are not cached. Corrupt Redis records are reported and reloaded. Read one key as one type: a read as another type does not use the local entry or join the load in flight.

The cache never closes the supplied client. With `ContextTimeoutEnabled` enabled, it uses the supplied client directly, preserving its hooks and shorter socket timeouts. Otherwise it uses a shared-pool timeout clone to limit each socket read and write to at most 100 ms; the clone retains hooks registered before `New`. The Redis read, the Redis write and `Delete` each have a 100 ms context budget; enable `ContextTimeoutEnabled` to apply the remaining context deadline to socket I/O. Pool acquisition, dial timeout, retry count and retry backoff are controlled by the application client; default retries and dial behavior can exceed 100 ms. For predictable fallback, configure those values explicitly as above. Redis commands can be retried if the client enables retries; `Delete` can have succeeded even if its final result is an error.

## Values and expiration

Ordinary values use JSON for Redis, and local storage keeps the value decoded from that same JSON, so the first read, a local hit and a Redis hit return the same content. Each local hit returns a `github.com/seaguest/deepcopy` copy without JSON work. A `T` that implements `proto.Message` uses ProtoJSON and `proto.Clone`; a Protobuf message struct used by value as `T` is not supported. Only what survives a JSON round trip is cached, from the first read on:

- A value that encodes but cannot be decoded, such as one with a non-nil interface field that has methods, returns an error and is not cached.
- Fields tagged `json:"-"` and unexported fields that JSON omits are reset, also in types that implement `DeepCopy() any`. Values held in `any` take their JSON types, so numbers become `float64` and can lose precision.
- Any private slice, map or pointer that a custom `UnmarshalJSON` fills is shared by all callers that hit the same local entry, even if `UnmarshalJSON` allocates it freshly. A type whose code changes such data in place, including through its own methods, must implement `DeepCopy() any`. Types that `deepcopy` handles itself, such as `big.Int`, are not affected.

A `nil` result is cached and returned as `nil`. A Protobuf explicit null remains distinct from a nil message. Non-nil empty collections remain empty.

TTL must be zero or a non-negative whole number of seconds whose retention calculation does not overflow. The load that writes an entry fixes when it stops being fresh. Redis retention is `RedisTTLFactor` times the writer's TTL, with a default factor of 4. A reader serves stale data for at most `RedisTTLFactor - 1` times its own TTL after freshness ends, so give all reads of a key the same TTL. Factor 1 disables the stale window. With zero TTL Redis retains the record indefinitely and local storage rechecks Redis after at most one minute.

## Failures and operations

Redis errors go to `OnError`, or to the default logger when no callback is supplied. Once `Close` is called nothing more is reported, including a failure that happened just before it and had not been reported yet. A loader error is returned to the waiting callers and is reported to `OnError` only when a stale value may have hidden it. If every caller gave up before the loader failed, it is neither returned nor reported, so a loader that must log its errors should do so itself. Local storage remains usable within its deadline during an outage. Pub/Sub is best effort. A disconnected instance may serve stale data within the allowed window. Subscription confirmation clears local storage. This cache is unsuitable for authorization, quotas or other decisions requiring immediate revocation.

Call `Delete` after the source update commits. It returns its errors and does not report them to `OnError`. It sends `DEL` and `PUBLISH` in one pipeline, so a delete error can mean that one of them succeeded. Do not repeat the source transaction on that basis. `Disabled(true)` runs the loader on every read and stores nothing, with the same JSON round trip, while `Delete` still invalidates shared data. `Close` stops cache-owned work without closing the application pool; later calls return `ErrClosed`. A user loader that ignores its context cannot be forcibly stopped.

Use Redis **6.2 or newer** with a standalone or Sentinel-managed primary. The required commands are `GET`, `SET`, `DEL`, `PUBLISH`, `SUBSCRIBE`, `UNSUBSCRIBE` and `PING`. Redis Cluster is not supported.

## Local memory

`localMaxBytes` limits an estimate, per `Cache` instance: each entry costs its key, its encoded size and a fixed 200 bytes. Measured heap use was 0.8 to 9 times the encoded size depending on type, so start at 1/4 to 1/5 of the heap you want to spend and check with pprof. The least recently used entries are removed first, an entry larger than the limit is not stored, and 0 disables local storage.

`LocalStats` returns the usable entries with their cost and the number of still-fresh entries that the limit pushed out. It locks local storage while it walks every entry.

`OnRead` is called once for each successful `Get` with the key, whether the value came from local storage, Redis or the loader, and whether it was stale. It may run concurrently and should return promptly.

## Tests

`go test -count=1 ./...` and `go vet ./...` run without Redis. Integration tests require `redis-server` in `PATH`. They start and stop an isolated instance with a private Unix socket, a temporary data directory, port 0 and persistence disabled. They never connect to an existing server.

```sh
go test -tags=integration -race -count=1 ./...
```

## Benchmarks

`BenchmarkLocal` measures cached reads of 1 KiB and 10 KiB nested Go and Protobuf values. `BenchmarkLocalParallel` measures concurrent strict reads with `OnRead` set. `BenchmarkEncodeRecord` measures encoding nested Go values. The integration benchmarks also measure Redis hits, cold bursts, simulated failures and timeouts. They report Redis operations and source loads alongside timing and allocations.

```sh
go test -tags=integration -run '^$' -bench '^Benchmark(Local|LocalParallel|EncodeRecord|ColdBatch|Fault|Timeout|RedisHit)$' -benchmem -benchtime=200ms -count=5 ./...
```

These measurements do not establish production capacity. See [DESIGN.md](DESIGN.md) for failure and invalidation boundaries.

## Upgrading from v1.2

v1.3.0 changes the API and requires Go 1.27.

| v1.2 | v1.3.0 |
| --- | --- |
| `Cache` interface | `*cache.Cache` |
| `New(GetConn(pool.Get), ...)` with redigo | `New(rdb, localMaxBytes, ...)` with a go-redis v9 `*redis.Client` |
| `err := c.GetObject(ctx, key, &v, ttl, f)` | `v, err := c.Get(ctx, key, ttl, load)` |
| `func() (any, error)` | `func(context.Context) (T, error)` |
| `GetPolicy(GetPolicyReturnExpired)` | default |
| `GetPolicy(GetPolicyReloadOnExpiry)` | `AllowStale(false)` on each read |
| `OnMetric` | `OnRead` and `LocalStats` |
| `OnError(func(ctx, err))`, required | `OnError(func(err))`, optional |
| `Separator`, `CleanInterval`, `DebugLog` | removed |
| no `Close` | `Close` |

The Redis record format also differs from v1.2, so do not let v1.2 and v1.3.0 processes share a namespace. A v1.2 process returns an error when it reads a v1.3.0 record, and a v1.3.0 process reloads and overwrites a v1.2 record. With separate namespaces, a `Delete` on one side does not invalidate the other.
