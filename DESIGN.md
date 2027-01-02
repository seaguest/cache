# Design

## Local storage and shared work

Each `Cache` maintains a bounded LRU of private snapshots, per-key in-flight loads and a Redis invalidation subscription. An ordinary source value is decoded from the JSON written to Redis before storage, so both tiers hold the same content, and a value that cannot be decoded is stored in neither. A Protobuf message is cloned. Each caller receives an independent copy without JSON work. Local entries and loads in flight carry their Go type: an entry of another type is not a hit, and a load of another type is replaced rather than joined. The local byte budget counts keys, encoded record sizes and a fixed cost per entry. It is an estimate of heap use, not a measurement. Oversized entries bypass local storage. Expired entries leave through the LRU.

Each load runs on its own goroutine with a context that keeps the starting caller's values but not its cancellation, bounded by `LoadTimeout` and canceled by `Close`. Each waiter can cancel independently. The stale value of a load is the usable local entry it started with, or else a stale Redis record. A default-policy waiter can receive it while strict waiters continue waiting for fresh data. A ready fresh result takes precedence and a usable stale result may mask a loader error, which then goes to `OnError`. Shared work stays registered until its write finishes. A panic on the load goroutine becomes the load's error. Closing detaches work and signals waiters, but cannot stop a callback that ignores its context.

## Cache-aside and the accepted race

A read is one `GET`. A load writes with one `SET` that expires after the retention, or never for TTL 0. `Delete` sends `DEL` and `PUBLISH` in one pipeline and then removes its own local entry, also when Redis fails.

Nothing ties a write to the deletes before it:

1. Client A misses and reads an old value from the source. Its write is delayed.
2. Client B commits a source update and deletes the key.
3. Client A writes the old value.

This is accepted. The old value stays fresh for up to the TTL. After that the default read policy can still return it once more while a refresh runs, until the retention ends. With TTL 0 it stays until the next `Delete` or overwrite, and local storage keeps rereading it.

A `Cache` narrows the race for its own loads: `Delete` detaches the running load, which then writes neither Redis nor local storage. A load that passed that check before `Delete` detached it can still write. A Pub/Sub message or a subscription confirmation does not detach loads. Use a new key version, not this cache, where an old value must never return.

## Deadlines and failures

A record carries the time it stops being fresh, on the writer's clock. The reader derives the end of the stale window from it and from its own TTL, so application hosts must be sufficiently synchronized. A TTL 0 record is rechecked locally after at most one minute.

A fresh local hit takes zero Redis round trips. A fresh Redis hit takes one. A miss, a stale refresh and a corrupt record take two, the read and the write. `Delete` takes one. The loader is a separate source operation. Errors and subscription traffic can add different work.

Redis failures are reported and do not stop the load, and the loaded value is still stored locally. Pub/Sub messages are hints rather than durable history. While disconnected, local storage remains available within its deadline. A received message removes the local entry, and each subscription confirmation clears local storage. Heartbeats keep idle subscriptions alive and receive failures trigger reconnection. The receiving goroutine owns connection closure.
