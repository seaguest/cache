package cache

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

const localBudget = 64 << 20

type entry struct {
	value                  any
	size                   int
	freshUntil, serveUntil time.Time
}

func (e *entry) fresh(now time.Time) bool  { return e.freshUntil.IsZero() || now.Before(e.freshUntil) }
func (e *entry) usable(now time.Time) bool { return e.serveUntil.IsZero() || now.Before(e.serveUntil) }

type localItem struct {
	key   string
	value *entry
	cost  int
}

type local struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   list.List
	used    int
}

func newLocal() *local { return &local{entries: make(map[string]*list.Element)} }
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

func (l *local) set(key string, e *entry) bool {
	cost := len(key) + e.size
	l.mu.Lock()
	defer l.mu.Unlock()
	if old := l.entries[key]; old != nil {
		l.remove(old)
	}
	if cost > localBudget {
		return false
	}
	el := l.order.PushFront(&localItem{key: key, value: e, cost: cost})
	l.entries[key] = el
	l.used += cost
	for l.used > localBudget {
		l.remove(l.order.Back())
	}
	return true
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

type localStat struct{ count, bytes int }

func (l *local) clean(now time.Time, namespace, separator string, collect bool) map[string]localStat {
	l.mu.Lock()
	defer l.mu.Unlock()
	var result map[string]localStat
	if collect {
		result = make(map[string]localStat)
	}
	for el := l.order.Back(); el != nil; {
		previous := el.Prev()
		item := el.Value.(*localItem)
		if !item.value.usable(now) {
			l.remove(el)
		} else if collect {
			kind := strings.SplitN(strings.TrimPrefix(item.key, namespace+":"), separator, 2)[0]
			stat := result[kind]
			stat.count++
			stat.bytes += item.value.size
			result[kind] = stat
		}
		el = previous
	}
	return result
}
