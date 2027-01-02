# Design

The library is a typed read-through over one Redis key per value, with a small local tier and one Pub/Sub channel per namespace to invalidate it. From go-redis's client-side caching it would need only a bounded map and a message on deletion, and both are small.

## Record

8 bytes of big-endian fresh-until time in Unix milliseconds (0 = never stale), then the value: JSON, or Protobuf for a pointer message. A nil message is the single byte 0, which no message encodes to. Both tiers hold records and every read decodes its own value, so nothing decoded is shared. The time is the writer's clock, so hosts must be sufficiently synchronized.

## Local tier

A map of records under one read-write lock; reads take the read lock only. Only fresh records are kept, until they turn stale and at most for one minute. An entry costs its key, its record and a measured fixed overhead. Over the limit, eviction walks the map in its iteration order, passes over each entry read since the last walk once, and drops the others until the new one fits.

## Invalidation

`Delete` sends `DEL` and `PUBLISH` in one pipeline and then drops its own entry and flight. One goroutine ranges over go-redis's `PubSub.ChannelWithSubscriptions`: a message drops its key, and a subscription confirmation, which also follows a reconnect, clears the local tier because anything may have been missed. The library has no reconnect, ping or timeout of its own.

The one minute bounds every missed invalidation, such as a silently lost connection or a read racing a `Delete`, and covers TTL 0. There is no other protection.

## Read and load

After a local miss, the callers of a key share a flight: it reads Redis once and, unless the record is fresh, calls the loader once. A stale record goes at once to the callers that allow it while the load goes on. The loaded record is kept locally and handed to the callers before it is written with `SET`. The flight lasts until the `SET` has ended, so no later caller loads again in between; `singleflight` cannot return a value before its function ends.

The read is part of the flight so that a caller cannot miss in Redis, find no flight because one has just ended, and load a second time.

Round trips: a local hit 0, a Redis hit 1, a miss or stale refresh 2 (the caller waits for the `GET` and the loader), `Delete` 1.

## Accepted races

Nothing ties a write to the deletes before it: a load that read the source before an update can write the old value after the delete. It stays until its expiry, or with TTL 0 until the next `Delete`. Use a new key version where an old value must never return.

Invalidation of other processes is asynchronous.
