# Design

The library is a typed read-through over one Redis key per value. The local tier and its invalidation belong to go-redis client-side caching: Redis tracks the keys each connection read and pushes an invalidation when one changes. The library therefore has no local store, no subscription and no long-lived goroutine.

## Record

8 bytes of big-endian fresh-until time in Unix milliseconds (0 = never stale), then the value: JSON, or Protobuf for a pointer message. A nil message is the single byte 0, which no message encodes to. Every read decodes its own value, so nothing decoded is shared. The time is the writer's clock, so hosts must be sufficiently synchronized.

## Read and load

`Get` reads with `GET`, which go-redis may answer from process memory; `AllowStale(false)` bypasses that. A miss or stale value joins one `singleflight` load per key, which shares the encoded record.

The load first reads Redis again, past the client-side cache. A local reply can outlive the `SET` of the previous load until its invalidation is applied, and without this read a second load starts. If Redis now holds a fresh record, the load returns it. Otherwise it calls the loader and writes with one `SET`. This read is skipped after a Redis or decode error.

Round trips: a local hit 0, a Redis hit 1, a miss or stale refresh 3 (2 after a read error), `Delete` 1.

## Accepted races

`Delete` is one `DEL`. Nothing ties a write to the deletes before it: a load that read the source before an update can write the old value after the delete. It stays until its expiry, or with TTL 0 until the next `Delete`. Use a new key version where an old value must never return.

Invalidation is asynchronous, also for the process that deletes.
