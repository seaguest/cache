// Package cache is a typed read-through cache in Redis with stale-while-refresh.
//
// Applications own the Redis client and supply a loader for each Get. With
// client-side caching enabled on the client, go-redis keeps replies in process
// memory and Redis invalidates them. Stale responses and invalidation are best
// effort. Use an authoritative store for decisions requiring immediate
// revocation.
package cache
