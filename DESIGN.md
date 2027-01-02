# Design

## Local storage and shared work

Each `Cache` maintains a bounded LRU of private snapshots, per-key in-flight loads and a Redis invalidation subscription. An ordinary source value is decoded from the JSON written to Redis before storage, so both tiers hold the same content, and a value that cannot be decoded is stored in neither. A Protobuf message is cloned. Each caller receives an independent copy without JSON work. Local entries and loads in flight carry their Go type: an entry of another type is not a hit, and a load of another type is replaced rather than joined. The local byte budget counts keys, encoded record sizes and a fixed cost per entry. It is an estimate of heap use, not a measurement. Oversized entries bypass local storage. Expired entries leave through the LRU.

Each load runs on its own goroutine with a context that keeps the starting caller's values but not its cancellation, bounded by `LoadTimeout` and canceled by `Close`. Each waiter can cancel independently. The stale value of a load is the usable local entry it started with, or else a stale Redis record. A default-policy waiter can receive it while strict waiters continue waiting for fresh data. A ready fresh result takes precedence and a usable stale result may mask a loader error, which then goes to `OnError`. Shared work stays registered until its fill finishes. A panic on the load goroutine becomes the load's error. Closing detaches work and signals waiters, but cannot stop a callback that ignores its context.

## Why a fill needs a marker

Consider a data key that is empty in Redis.

1. Client A claims a marker and reads an old value from the source. Its fill is delayed.
2. Client B commits a source update and successfully deletes the cache key. The data key was already empty, so deleting the data key alone changes nothing.
3. Client A finishes and tries to write the old value.

A standalone `SET NX` does not connect the later write to the delete. The claim script reads the data and its TTL and, if there is no data, creates or reads a shared marker in the same atomic step, before the loader runs. A stale or corrupt record takes a second call, after the stale value was offered to waiters, which claims the marker and reads the data again. Delete removes both the data and the marker, including when the data key is absent. The fill script writes only if the same marker remains. In this example, B removes the marker and A's late fill is rejected.

Clients do not wait for a cross-process lock. They can load concurrently against the same marker. The first still-fresh result that reaches the fill script consumes the marker and writes. Later fills are rejected. The script also checks the freshness deadline before consuming the marker. Otherwise an old result delayed past freshness could take the marker from a newer load and prevent that newer result from being stored.

This fence requires participating writers to use the protocol, Redis to retain acknowledged writes, and loaders to read committed source data after claiming the marker. A rejected shared fill is not installed locally. A locally detached load cannot be installed locally either.

## Deadlines and failures

The freshness deadline controls whether a value is fresh. A separate retention deadline limits stale serving. Redis reads include PTTL in one script and the local retention deadline is measured from request start, so network delay cannot extend it. Writes use an absolute `PXAT` deadline. Redis and application host clocks must be sufficiently synchronized.

A fresh local hit takes zero Redis round trips. A fresh Redis hit typically takes one. A cold load that fills Redis typically takes two, the claim and the conditional fill. A stale refresh takes three. Scripts run by hash, so a Redis that does not have one yet costs one more round trip. The loader is a separate source operation. Errors, deletes and subscription traffic can add different work.

Redis failures are reported and bypass shared writes. A successful source load can still populate local storage. Pub/Sub messages are hints rather than durable history. While disconnected, local storage remains available within its deadline. Each subscription confirmation clears local storage and revokes older local installation rights. Heartbeats keep idle subscriptions alive and receive failures trigger reconnection. The receiving goroutine owns connection closure.
