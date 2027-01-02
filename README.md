# cache

A typed Go read-through cache in Redis with stale-while-refresh. Each `Get` supplies its loader, and the loader's result type is the type returned. With [client-side caching](https://redis.io/docs/latest/develop/reference/client-side-caching/), go-redis keeps replies in process memory and Redis tells it which keys changed. Go 1.27 or newer is required.

## Client

```go
rdb := redis.NewClient(&redis.Options{
    Addr:     "127.0.0.1:6379",
    Protocol: 3, // client-side caching needs RESP3
    ClientSideCacheConfig: &redis.ClientSideCacheConfig{MaxMemoryBytes: 64 << 20},

    ContextTimeoutEnabled: true,
    DialTimeout:           100 * time.Millisecond,
    DialerRetries:         1,
    ReadTimeout:           100 * time.Millisecond,
    WriteTimeout:          100 * time.Millisecond,
    PoolTimeout:           100 * time.Millisecond,
    MaxRetries:            -1,
})
defer rdb.Close()

c := cache.New(rdb)
```

The library sets no Redis timeouts of its own. Choose them here; the go-redis defaults are seconds and include retries.

`ClientSideCacheConfig` is the local tier. An entry larger than 1/16 of `MaxMemoryBytes` is not stored. go-redis marks client-side caching experimental; it needs RESP3, DB 0 and no credentials provider. Without it the library works and every hit costs one round trip. `rdb.CSCStats()` counts local hits, and a `ClientSideCacheConfig.Sizer` sees each key and its size.

## Use

```go
key := productKey(shopID, productID)
product, err := c.Get(ctx, key, 5*time.Minute, func(ctx context.Context) (*Product, error) {
    return products.Find(ctx, shopID, productID)
})

// After the source transaction commits:
err = c.Delete(ctx, key)
```

Include tenant, resource and schema version in each key. A key must identify one type, one result and interchangeable loaders.

| Situation | Behavior |
| --- | --- |
| Fresh value | Return it, from process memory or Redis. |
| Stale value | Return it and refresh in the background. |
| Stale value with `AllowStale(false)` | Wait for the refresh. |
| Miss | Run the loader and write Redis. |
| Redis or record error | Report it and treat it as a miss. |

`AllowStale(false)` also reads Redis itself instead of the client-side cache.

A miss or a stale value starts one load per key in a `Cache`; all callers of that key share it. Its context keeps the values of the caller that started it but not its cancellation, and ends after `LoadTimeout` (10 seconds by default). A canceled caller returns its `ctx.Err()` while the load continues. Each caller decodes its own copy of the result. Loader errors and panics are returned to the waiting callers, reported once to `OnError` and not cached.

## Values and expiration

Values are stored as JSON, or as Protobuf when `T` is a pointer message. A Protobuf message struct used by value is not supported. Only what survives encoding is returned, from the first read on. `nil` is cached and returned as `nil`.

TTL must be zero or a non-negative whole number of seconds. A value is fresh for the TTL of the load that wrote it, and Redis keeps it for `RedisTTLFactor` times that TTL (default 4); until Redis removes it, it can be returned stale. With TTL 0 it stays fresh and has no expiry.

Other options: `Namespace`, `Disabled` (call the loader on every read and store nothing), `OnRead(key, source, stale)` and `OnError`. Without `OnError`, errors go to `slog`. `Delete` returns its error.

## Limits

- After `Delete`, a default read may return the old value until the invalidation is applied. go-redis checks idle connections every 5 ms by default. `AllowStale(false)` reads Redis itself.
- A load that began before `Delete` may write the old value back, for up to TTL times `RedisTTLFactor`, or with TTL 0 until the next `Delete`. A `Get` after `Delete` can join such a load.
- Local entries die with the connection that read them, so a Redis outage leaves no local tier.
- Do not use this cache for authorization, quotas or other decisions that need immediate revocation.

Redis Cluster is not supported.

## Tests

`go test ./...` needs no server. `go test -tags=integration ./...` starts its own `redis-server` from `PATH` on a private Unix socket.

## Upgrading from v1.2

v1.3.0 changes the API.

| v1.2 | v1.3.0 |
| --- | --- |
| `Cache` interface | `*cache.Cache` |
| `New(GetConn(pool.Get), ...)` with redigo | `New(rdb, ...)` with a go-redis v9 `*redis.Client` |
| `err := c.GetObject(ctx, key, &v, ttl, f)` | `v, err := c.Get(ctx, key, ttl, load)` |
| `func() (any, error)` | `func(context.Context) (T, error)` |
| `GetPolicy(GetPolicyReturnExpired)` | default |
| `GetPolicy(GetPolicyReloadOnExpiry)` | `AllowStale(false)` on each read |
| `OnMetric` | `OnRead` and `rdb.CSCStats()` |
| `OnError(func(ctx, err))`, required | `OnError(func(err))`, optional |
| `Separator`, `CleanInterval`, `DebugLog` | removed |

The record format differs too, so give v1.2 and v1.3.0 processes different namespaces. A `Delete` on one side then does not invalidate the other.
