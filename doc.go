// Package cache provides a two-tier read-through cache backed by Redis.
//
// Applications own the Redis pool, supply a typed loader for each Get, and call
// Close when finished. Stale responses and invalidation are best effort. Use an
// authoritative store for decisions requiring immediate revocation.
package cache
