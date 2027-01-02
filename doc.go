// Package cache is a typed read-through cache in Redis with stale-while-refresh.
//
// Applications own the Redis client and supply a loader for each Get. Fresh
// values are also kept in process memory for at most a minute, and Delete drops
// them in every process through Redis Pub/Sub. Stale responses and invalidation
// of other processes are best effort. Use an authoritative store for decisions
// requiring immediate revocation.
package cache
