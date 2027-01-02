package cache

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

// entryOverhead is the measured approximate fixed cost of an entry in bytes.
const entryOverhead = 200

// LocalEntry describes one usable local entry.
type LocalEntry struct {
	Key   string
	Bytes int64 // estimated cost against localMaxBytes
}

// LocalStats is a snapshot of the local tier.
type LocalStats struct {
	Entries []LocalEntry
	Evicted uint64 // entries still fresh when the size limit removed them
}

type entry struct {
	value                  any // *T
	size                   int // encoded record length
	freshUntil, serveUntil time.Time
}

func (e *entry) fresh(now time.Time) bool  { return e.freshUntil.IsZero() || now.Before(e.freshUntil) }
func (e *entry) usable(now time.Time) bool { return e.serveUntil.IsZero() || now.Before(e.serveUntil) }

type localItem struct {
	key   string
	value *entry
	cost  int64
}

// local is an LRU bounded by the estimated cost of its entries.
type local struct {
	mu        sync.Mutex
	entries   map[string]*list.Element
	order     list.List
	used, max int64
	evicted   uint64
}

func newLocal(max int64) *local { return &local{max: max, entries: make(map[string]*list.Element)} }

func (l *local) get(key string) *entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	el := l.entries[key]
	if el == nil {
		return nil
	}
	l.order.MoveToFront(el)
	return el.Value.(*localItem).value
}

func (l *local) set(key string, e *entry) {
	cost := int64(len(key) + e.size + entryOverhead)
	l.mu.Lock()
	defer l.mu.Unlock()
	if old := l.entries[key]; old != nil {
		l.remove(old)
	}
	if cost > l.max {
		return
	}
	l.entries[key] = l.order.PushFront(&localItem{key: key, value: e, cost: cost})
	l.used += cost
	for l.used > l.max {
		oldest := l.order.Back()
		if oldest.Value.(*localItem).value.fresh(time.Now()) {
			l.evicted++
		}
		l.remove(oldest)
	}
}

func (l *local) remove(el *list.Element) {
	it := el.Value.(*localItem)
	delete(l.entries, it.key)
	l.order.Remove(el)
	l.used -= it.cost
}

func (l *local) delete(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if el := l.entries[key]; el != nil {
		l.remove(el)
	}
}

func (l *local) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = make(map[string]*list.Element)
	l.order.Init()
	l.used = 0
}

func (l *local) stats(prefix string) LocalStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, result := time.Now(), LocalStats{Evicted: l.evicted}
	for el := l.order.Front(); el != nil; el = el.Next() {
		if item := el.Value.(*localItem); item.value.usable(now) {
			result.Entries = append(result.Entries, LocalEntry{Key: strings.TrimPrefix(item.key, prefix), Bytes: item.cost})
		}
	}
	return result
}
