package cache

import (
	"container/list"
	"sync"
)

type lruPair[K comparable, V any] struct {
	key  K
	val  V
	size int
}

type lruCache[K comparable, V any] struct {
	mu         sync.Mutex
	ll         *list.List
	items      map[K]*list.Element
	maxEntries int
	maxBytes   int
	totalBytes int
	sizeOf     func(V) int
}

func newLRUCache[K comparable, V any](maxEntries, maxBytes int, sizeOf func(V) int) *lruCache[K, V] {
	return &lruCache[K, V]{
		ll:         list.New(),
		items:      make(map[K]*list.Element),
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		sizeOf:     sizeOf,
	}
}

func (c *lruCache[K, V]) get(key K, touch bool) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	pair, ok := elem.Value.(lruPair[K, V])
	if !ok {
		var zero V
		return zero, false
	}
	if touch {
		c.ll.MoveToFront(elem)
	}
	return pair.val, true
}

func (c *lruCache[K, V]) getOrDelete(key K, keep func(V) bool) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	pair, ok := elem.Value.(lruPair[K, V])
	if !ok || !keep(pair.val) {
		c.ll.Remove(elem)
		delete(c.items, key)
		c.totalBytes -= pair.size
		var zero V
		return zero, false
	}
	return pair.val, true
}

func (c *lruCache[K, V]) put(key K, val V, onEvict func(K, V)) bool {
	itemSize := 0
	if c.sizeOf != nil {
		itemSize = c.sizeOf(val)
	}
	if c.maxBytes > 0 && itemSize > c.maxBytes {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	next := lruPair[K, V]{key: key, val: val, size: itemSize}
	if elem, ok := c.items[key]; ok {
		if old, isPair := elem.Value.(lruPair[K, V]); isPair {
			c.totalBytes -= old.size
		}
		elem.Value = next
		c.ll.MoveToFront(elem)
		c.totalBytes += itemSize
	} else {
		elem := c.ll.PushFront(next)
		c.items[key] = elem
		c.totalBytes += itemSize
	}
	c.evictOverflowLocked(onEvict)
	return true
}

func (c *lruCache[K, V]) evictOverflowLocked(onEvict func(K, V)) {
	for c.overBudgetLocked() {
		tail := c.ll.Back()
		if tail == nil {
			return
		}
		c.ll.Remove(tail)
		old, isPair := tail.Value.(lruPair[K, V])
		if !isPair {
			continue
		}
		delete(c.items, old.key)
		c.totalBytes -= old.size
		if onEvict != nil {
			onEvict(old.key, old.val)
		}
	}
}

func (c *lruCache[K, V]) overBudgetLocked() bool {
	if c.maxEntries > 0 && c.ll.Len() > c.maxEntries {
		return true
	}
	return c.maxBytes > 0 && c.totalBytes > c.maxBytes
}

func (c *lruCache[K, V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
