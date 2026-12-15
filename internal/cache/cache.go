// Package cache is a small generic TTL cache that de-duplicates concurrent
// loads of the same key, so a burst of UI requests triggers one upstream call.
package cache

import (
	"context"
	"strings"
	"sync"
	"time"
)

type entry[V any] struct {
	val     V
	err     error
	at      time.Time
	done    chan struct{}
	loading bool
	stale   bool // invalidated while loading: the result must not be cached
}

type Cache[V any] struct {
	ttl         time.Duration
	loadTimeout time.Duration
	mu          sync.Mutex
	m           map[string]*entry[V]
}

func New[V any](ttl time.Duration) *Cache[V] {
	return &Cache[V]{ttl: ttl, loadTimeout: 2 * time.Minute, m: map[string]*entry[V]{}}
}

// WithLoadTimeout sets how long one background load may run (default two
// minutes) and returns c.
func (c *Cache[V]) WithLoadTimeout(d time.Duration) *Cache[V] {
	c.loadTimeout = d
	return c
}

// Get returns the cached value for key or calls load. Errors are not cached.
// fresh=true bypasses the cached value. The load runs detached from ctx (one
// aborted request must not fail every waiter), but Get itself returns as soon
// as ctx is done; the load then finishes in the background and is cached.
func (c *Cache[V]) Get(ctx context.Context, key string, fresh bool, load func(context.Context) (V, error)) (V, error) {
	var zero V
	for {
		c.mu.Lock()
		e := c.m[key]
		if e != nil && e.loading {
			done := e.done
			c.mu.Unlock()
			select {
			case <-done:
				continue // re-check: the loader may have failed
			case <-ctx.Done():
				return zero, ctx.Err()
			}
		}
		if e != nil && !fresh && e.err == nil && time.Since(e.at) < c.ttl {
			v := e.val
			c.mu.Unlock()
			return v, nil
		}
		e = c.startLocked(ctx, key, load)
		c.mu.Unlock()
		select {
		case <-e.done:
			return e.val, e.err
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	}
}

// Peek returns a fresh cached value without loading.
func (c *Cache[V]) Peek(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[key]; e != nil && !e.loading && e.err == nil && time.Since(e.at) < c.ttl {
		return e.val, true
	}
	var zero V
	return zero, false
}

// startLocked registers a loading entry and runs load in a goroutine bounded
// by the load timeout. c.mu must be held.
func (c *Cache[V]) startLocked(ctx context.Context, key string, load func(context.Context) (V, error)) *entry[V] {
	e := &entry[V]{done: make(chan struct{}), loading: true}
	c.m[key] = e
	go func() {
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.loadTimeout)
		v, err := load(lctx)
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		e.val, e.err, e.loading = v, err, false
		if err != nil || e.stale {
			if c.m[key] == e {
				delete(c.m, key)
			}
		} else {
			e.at = time.Now()
		}
		close(e.done)
	}()
	return e
}

// InvalidatePrefix drops every key starting with prefix.
func (c *Cache[V]) InvalidatePrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.m {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if e.loading {
			e.stale = true // the in-flight load predates the change
		} else {
			delete(c.m, k)
		}
	}
}
