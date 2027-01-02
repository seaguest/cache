# Design

The library is a typed read-through over one Redis key per value, with a small local tier and one Pub/Sub channel per namespace to invalidate it. From go-redis's client-side caching it would need only a bounded map and a message on deletion, and both are small.

## Record

8 bytes of big-endian fresh-until time in Unix milliseconds (0 = never stale), then the value: JSON, or Protobuf for a pointer message. A nil message is the single byte 0, which no message encodes to. Both tiers hold records and every read decodes its own value, so nothing decoded is shared. The time is the writer's clock, so hosts must be sufficiently synchronized.

## Local tier

A map of records under one read-write lock; reads take the read lock only. A record stays until the end of its stale window, fresh-until plus `RedisTTLFactor - 1` TTLs, and at most for one minute, so that an expired value is served from memory while it is refreshed. An entry costs its key, its record and a measured fixed overhead. Over the limit, eviction walks the map in its iteration order, passes over each entry read since the last walk once, and drops the others until the new one fits.

## Invalidation

`Delete` sends `DEL` and `PUBLISH` in one pipeline and then drops its own entry and flight. One goroutine ranges over go-redis's `PubSub.ChannelWithSubscriptions`: a message drops its key, and a subscription confirmation, which also follows a reconnect, clears the local tier because anything may have been missed. The library has no reconnect, ping or timeout of its own.

The one minute bounds every missed invalidation, such as a silently lost connection or a read racing a `Delete`, and covers TTL 0. There is no other protection.

## Read and load

`Get` takes the record from the local tier, which `AllowStale(false)` skips, or else reads it from Redis in the caller. A fresh record is returned, and so is a stale one where allowed, after starting a flight that nothing waits for. Anything else, including a record that does not decode, joins the flight of the key and waits.

A flight is one load. The loaded record is kept locally and handed to the callers before it is written with `SET`. The flight lasts until the `SET` has ended, so no later caller loads again in between; `singleflight` cannot return a value before its function ends. A flight started for a record that was stale locally reads Redis first, so that processes do not all load a key that one of them has already refreshed.

A caller may read just before a flight ends and then find none to join. The flight stores locally before it leaves the map, so a caller that finds no flight looks in the local tier once more, under the same lock. `AllowStale(false)` callers do not, and can load a second time in that window.

Round trips the caller waits for: a local hit, fresh or stale, 0; a Redis hit 1; a miss the `GET` and the loader. `Delete` takes 1.

## Accepted races

Nothing ties a write to the deletes before it: a load that read the source before an update can write the old value after the delete. It stays until its expiry, or with TTL 0 until the next `Delete`. Use a new key version where an old value must never return.

Invalidation of other processes is asynchronous.
