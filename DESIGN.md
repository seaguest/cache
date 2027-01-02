# Design

## Local storage and shared work

Each client maintains a bounded LRU of private snapshots, per-key in-flight loads and a Redis invalidation subscription. An ordinary source value is decoded from the JSON written to Redis before storage, so both tiers hold the same content, and a value that cannot be decoded is stored in neither. A Protobuf message is cloned. Each caller receives an independent copy without JSON work. The L1 byte budget counts keys and encoded payload sizes. It does not measure the full Go heap overhead. Oversized entries bypass L1.

Each waiter can cancel independently. A default-policy waiter can receive a usable stale entry while strict waiters continue waiting for fresh data. A ready fresh result takes precedence and a usable stale result may mask a loader error. After returning, the cache does not access that caller's destination again. Shared work stays registered until its fill finishes. Closing detaches work and signals waiters, but cannot interrupt arbitrary user callbacks.

## Why fills use two scripts

Consider a data key that is empty in Redis.

1. Client A claims a marker and reads an old value from the source. Its fill is delayed.
2. Client B commits a source update and successfully deletes the cache key. The data key was already empty, so deleting the data key alone changes nothing.
3. Client A finishes and tries to write the old value.

A standalone `SET NX` does not connect the later write to the delete. The claim script creates or reads a shared marker and rechecks the data and its TTL atomically before the loader runs. Delete removes both the data and the marker, including when the data key is absent. The fill script writes only if the same marker remains. In this example, B removes the marker and A's late fill is rejected.

Clients do not wait for a cross-process lock. They can load concurrently against the same marker. The first still-fresh result that reaches the fill script consumes the marker and writes. Later fills are rejected. The script also checks the freshness deadline before consuming the marker. Otherwise an old result delayed past freshness could take the marker from a newer load and prevent that newer result from being stored.

This fence requires participating writers to use the protocol, Redis to retain acknowledged writes, and loaders to read committed source data after claiming the marker. A rejected shared fill does not install into L1. A locally detached load cannot install into L1 either.

## Deadlines and failures

The freshness deadline controls whether a value is fresh. A separate retention deadline limits stale serving. Redis reads include PTTL in one script and the local retention deadline is measured from request start, so network delay cannot extend it. Writes use an absolute `PXAT` deadline. Redis and application host clocks must be sufficiently synchronized.

A fresh L1 hit takes zero Redis round trips. A fresh Redis hit typically takes one. A cold load that fills Redis typically takes three, covering the read, marker claim and conditional fill. The loader is a separate source operation. Stale refreshes, errors, deletes and subscription traffic can add different work.

Redis failures are reported and bypass shared writes. A successful source load can still populate L1. Pub/Sub messages are hints rather than durable history. While disconnected, L1 remains available within its deadline. Each subscription confirmation clears L1 and revokes older local installation rights. Heartbeats keep idle subscriptions alive and receive failures trigger reconnection. The receiving goroutine owns connection closure.
