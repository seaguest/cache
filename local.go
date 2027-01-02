package cache

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

// entryOverhead is the measured approximate fixed cost of an entry in bytes.
const entryOverhead = 200

// localRecheckInterval is how long a TTL 0 value is served locally before Redis is read again.
const localRecheckInterval = time.Minute

// LocalEntry describes one usable local entry.
type LocalEntry struct {
	Key   string
	Bytes int64 // estimated cost against localMaxBytes
}

// LocalStats is a snapshot of the local tier.
type LocalStats struct {
	Entries      []LocalEntry
	EvictedFresh uint64 // entries still fresh when the size limit removed them
}

type entry struct {
	value                  any // *T
	size                   int // encoded record length
	freshUntil, serveUntil time.Time
}

func (e *entry) fresh(now time.Time) bool  { return e.freshUntil.IsZero() || now.Before(e.freshUntil) }
func (e *entry) usable(now time.Time) bool { return e.serveUntil.IsZero() || now.Before(e.serveUntil) }

type lruItem struct {
	key   string
	entry *entry
	cost  int64
}

// lru is an LRU bounded by the estimated cost of its entries.
type lru struct {
	mu                  sync.Mutex
	entries             map[string]*list.Element
	order               list.List
	usedBytes, maxBytes int64
	evictedFresh        uint64
}

func newLRU(maxBytes int64) *lru {
	return &lru{maxBytes: maxBytes, entries: make(map[string]*list.Element)}
}

func (l *lru) get(key string) *entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	el := l.entries[key]
	if el == nil {
		return nil
	}
	l.order.MoveToFront(el)
	return el.Value.(*lruItem).entry
}

func (l *lru) set(key string, e *entry) {
	cost := int64(len(key) + e.size + entryOverhead)
	l.mu.Lock()
	defer l.mu.Unlock()
	if old := l.entries[key]; old != nil {
		l.remove(old)
	}
	if cost > l.maxBytes {
		return
	}
	l.entries[key] = l.order.PushFront(&lruItem{key: key, entry: e, cost: cost})
	l.usedBytes += cost
	for l.usedBytes > l.maxBytes {
		oldest := l.order.Back()
		if oldest.Value.(*lruItem).entry.fresh(time.Now()) {
			l.evictedFresh++
		}
		l.remove(oldest)
	}
}

func (l *lru) remove(el *list.Element) {
	item := el.Value.(*lruItem)
	delete(l.entries, item.key)
	l.order.Remove(el)
	l.usedBytes -= item.cost
}

func (l *lru) delete(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if el := l.entries[key]; el != nil {
		l.remove(el)
	}
}

func (l *lru) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = make(map[string]*list.Element)
	l.order.Init()
	l.usedBytes = 0
}

func (l *lru) stats(prefix string) LocalStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, result := time.Now(), LocalStats{EvictedFresh: l.evictedFresh}
	for el := l.order.Front(); el != nil; el = el.Next() {
		if item := el.Value.(*lruItem); item.entry.usable(now) {
			result.Entries = append(result.Entries, LocalEntry{Key: strings.TrimPrefix(item.key, prefix), Bytes: item.cost})
		}
	}
	return result
}
