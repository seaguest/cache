# cache

A typed Go read-through cache in Redis with stale-while-refresh. Each `Get` supplies its loader, and the loader's result type is the type returned. Values are also kept in process memory, and `Delete` drops them in every process through Redis Pub/Sub. Go 1.27 or newer is required.

## Client

```go
rdb := redis.NewClient(&redis.Options{
    Addr: "127.0.0.1:6379",
    ContextTimeoutEnabled: true,
    DialTimeout:           100 * time.Millisecond,
    DialerRetries:         1,
    ReadTimeout:           100 * time.Millisecond,
    WriteTimeout:          100 * time.Millisecond,
    PoolTimeout:           100 * time.Millisecond,
    MaxRetries:            -1,
})
defer rdb.Close()

c := cache.New(rdb, 64<<20) // local tier of about 64 MiB
defer c.Close()
```

The library sets no Redis timeouts of its own. Choose them here; the go-redis defaults are seconds and include retries.

The second argument of `New` bounds the local tier by the size of its keys and encoded values plus a fixed cost per entry; an entry above the bound is not stored, and 0 keeps nothing. When the tier is full, entries not read recently go first. A value that was fresh when it was loaded or read is kept locally until the end of its stale window and at most for one minute; once stale, it is returned from memory while it is refreshed. A value that is already stale when read from Redis is returned but not kept locally. `LocalStats` lists the entries. `Close` ends the subscription to invalidations; close the cache before the client.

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
| Fresh value | Return it, from process memory or Redis. Each read decodes its own copy. |
| Stale value | Return it and refresh in the background. |
| Stale value with `AllowStale(false)` | Wait for the refresh. |
| Miss | Run the loader and write Redis. |
| Redis or record error | Report it and treat it as a miss. |

`AllowStale(false)` also skips the local tier.

Concurrent callers of a key in one `Cache` share one load on a miss or a stale value. The loader's context keeps the values of the caller that started the load but not its cancellation, and ends after `LoadTimeout` (10 seconds by default). A canceled caller returns its `ctx.Err()` while the load continues. Callers get the value as soon as the loader returns; the write to Redis follows. Loader errors and panics are returned to the waiting callers, reported once to `OnError` and not cached. When a key turns stale, each process that reads it loads it once.

## Values and expiration

Values are stored as JSON, or as Protobuf when `T` is a pointer message. A Protobuf message struct used by value is not supported. Only what survives encoding is returned, from the first read on. `nil` is cached and returned as `nil`.

TTL must be zero or a non-negative whole number of seconds. A value is fresh for the TTL of the load that wrote it, and Redis keeps it for `RedisTTLFactor` times that TTL (default 4); until Redis removes it, it can be returned stale. With TTL 0 it stays fresh and has no expiry.

Other options: `Namespace`, `Disabled` (call the loader on every read and store nothing), `OnRead(key, source, stale)` and `OnError`. Without `OnError`, errors go to `slog`. `Delete` returns its error.

## Limits

- `Delete` is visible to its own process when it returns. Another process may serve the deleted value until the message arrives, and for at most one minute if its connection is lost.
- A load that began before `Delete` may write the old value back to Redis, for up to TTL times `RedisTTLFactor`, or with TTL 0 until the next `Delete`. A read that races with `Delete` may also keep the old value locally, for at most one minute.
- One key has one type.
- Do not use this cache for authorization, quotas or other decisions that need immediate revocation.

Redis Cluster is not supported.

## Tests

`go test ./...` needs no server. `go test -tags=integration ./...` starts its own `redis-server` from `PATH` on a private Unix socket.

## Upgrading from v1.2

v1.3.0 changes the API.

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

The record format differs too, so give v1.2 and v1.3.0 processes different namespaces. A `Delete` on one side then does not invalidate the other.
