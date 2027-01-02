package cache

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"time"
)

// localLifetime is the longest a value is served locally before Redis is read
// again. It bounds every missed invalidation.
const localLifetime = time.Minute

// itemOverhead is the heap cost of a local entry beyond its key and record,
// measured between 1,000 and 300,000 entries: 76 to 118 bytes.
const itemOverhead = 112

// LocalEntry describes one local entry.
type LocalEntry struct {
	Key   string
	Bytes int64 // cost against localMaxBytes
}

type item struct {
	record  []byte
	expires time.Time
	used    atomic.Bool // read since eviction last passed over it
}

// local is the process-local tier: fresh records, bounded by their size.
type local struct {
	mu              sync.RWMutex
	items           map[string]*item
	bytes, maxBytes int64
}

func newLocal(maxBytes int64) *local {
	return &local{maxBytes: maxBytes, items: map[string]*item{}}
}

func cost(key string, record []byte) int64 { return int64(len(key) + len(record) + itemOverhead) }

func (l *local) get(key string) []byte {
	l.mu.RLock()
	it := l.items[key]
	l.mu.RUnlock()
	if it == nil || !time.Now().Before(it.expires) {
		return nil
	}
	// Loading first keeps hot entries from being written on every read.
	if !it.used.Load() {
		it.used.Store(true)
	}
	return it.record
}

// set keeps record, which the caller knows to be fresh, until it turns stale
// and at most for localLifetime.
func (l *local) set(key string, record []byte) {
	lifetime := localLifetime
	if freshUntil := int64(binary.BigEndian.Uint64(record)); freshUntil != 0 {
		lifetime = min(lifetime, time.Until(time.UnixMilli(freshUntil)))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.remove(key)
	size := cost(key, record)
	if size > l.maxBytes {
		return
	}
	// Map order is the eviction order. An entry read since the last pass gets
	// another one.
	for l.bytes+size > l.maxBytes {
		for other, it := range l.items {
			if l.bytes+size <= l.maxBytes {
				break
			}
			if !it.used.Swap(false) {
				l.remove(other)
			}
		}
	}
	l.items[key] = &item{record: record, expires: time.Now().Add(lifetime)}
	l.bytes += size
}

// remove requires l.mu.
func (l *local) remove(key string) {
	if it := l.items[key]; it != nil {
		l.bytes -= cost(key, it.record)
		delete(l.items, key)
	}
}

func (l *local) delete(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.remove(key)
}

func (l *local) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.items)
	l.bytes = 0
}

// entries returns the unexpired entries, without prefix in their keys.
func (l *local) entries(prefix string) []LocalEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	now := time.Now()
	var entries []LocalEntry
	for key, it := range l.items {
		if now.Before(it.expires) {
			entries = append(entries, LocalEntry{Key: key[len(prefix):], Bytes: cost(key, it.record)})
		}
	}
	return entries
}
