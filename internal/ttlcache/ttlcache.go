// Package ttlcache is a bounded LRU of short-lived values with one shared
// load per key. The auth script's HTTP calls and the media policy's link
// decisions use it to stop asking the platform the same question on every
// file request.
package ttlcache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Key is a SHA-256 of whatever the cached answer depends on. Callers hash
// tokens into it, so the cache never holds a credential.
type Key [sha256.Size]byte

// DefaultMaxEntries applies when New gets zero or less.
const DefaultMaxEntries = 10000

type entry[V any] struct {
	key     Key
	value   V
	expires time.Time
}

// Cache keeps values until their own TTL passes; past MaxEntries the least
// recently used one goes first.
type Cache[V any] struct {
	// Now is the clock; tests replace it.
	Now func() time.Time

	maxEntries int
	mu         sync.Mutex
	items      map[Key]*list.Element
	order      *list.List // front: most recently used
	flight     singleflight.Group
}

// New returns an empty cache holding at most maxEntries values.
func New[V any](maxEntries int) *Cache[V] {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	return &Cache[V]{Now: time.Now, maxEntries: maxEntries, items: make(map[Key]*list.Element), order: list.New()}
}

// Get returns a value that has not expired.
func (c *Cache[V]) Get(key Key) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	elem, ok := c.items[key]
	if !ok {
		return zero, false
	}
	e := elem.Value.(*entry[V])
	if !c.Now().Before(e.expires) {
		c.order.Remove(elem)
		delete(c.items, key)
		return zero, false
	}
	c.order.MoveToFront(elem)
	return e.value, true
}

// Put keeps value for ttl; ttl of zero or less keeps nothing.
func (c *Cache[V]) Put(key Key, value V, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	expires := c.Now().Add(ttl)
	if elem, ok := c.items[key]; ok {
		e := elem.Value.(*entry[V])
		e.value, e.expires = value, expires
		c.order.MoveToFront(elem)
		return
	}
	c.items[key] = c.order.PushFront(&entry[V]{key: key, value: value, expires: expires})
	for c.order.Len() > c.maxEntries {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*entry[V]).key)
	}
}

// Len counts the values held, expired ones included until they are touched.
func (c *Cache[V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Fetch returns a fresh value or calls load once for all concurrent callers
// of the same key. load returns how long to keep its value; zero keeps it
// from the cache, which is how errors and refusals stay uncached. load runs
// detached from the first caller's cancellation, so its own client timeout
// must bound it; each caller still stops waiting when its context ends.
func (c *Cache[V]) Fetch(ctx context.Context, key Key, load func(context.Context) (V, time.Duration, error)) (V, error) {
	if value, ok := c.Get(key); ok {
		return value, nil
	}
	ch := c.flight.DoChan(string(key[:]), func() (any, error) {
		if value, ok := c.Get(key); ok {
			return value, nil
		}
		value, ttl, err := load(context.WithoutCancel(ctx))
		if err != nil {
			return value, err
		}
		c.Put(key, value, ttl)
		return value, nil
	})
	var zero V
	select {
	case result := <-ch:
		value, _ := result.Val.(V)
		if result.Err != nil {
			return zero, result.Err
		}
		return value, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
