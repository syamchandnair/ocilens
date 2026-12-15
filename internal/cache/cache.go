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
}

type Cache[V any] struct {
	ttl time.Duration
	mu  sync.Mutex
	m   map[string]*entry[V]
}

func New[V any](ttl time.Duration) *Cache[V] { return &Cache[V]{ttl: ttl, m: map[string]*entry[V]{}} }

// Get returns the cached value for key or calls load. Errors are not cached.
// fresh=true bypasses the cached value.
func (c *Cache[V]) Get(ctx context.Context, key string, fresh bool, load func(context.Context) (V, error)) (V, error) {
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
				var zero V
				return zero, ctx.Err()
			}
		}
		if e != nil && !fresh && e.err == nil && time.Since(e.at) < c.ttl {
			v := e.val
			c.mu.Unlock()
			return v, nil
		}
		e = &entry[V]{done: make(chan struct{}), loading: true}
		c.m[key] = e
		c.mu.Unlock()

		// Detach from the caller's cancellation so one aborted request does
		// not fail every waiter; bound it instead.
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		v, err := load(lctx)
		cancel()

		c.mu.Lock()
		if err != nil {
			delete(c.m, key)
		} else {
			e.val, e.at, e.loading = v, time.Now(), false
		}
		close(e.done)
		c.mu.Unlock()
		return v, err
	}
}

// InvalidatePrefix drops every key starting with prefix.
func (c *Cache[V]) InvalidatePrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.m {
		if !e.loading && strings.HasPrefix(k, prefix) {
			delete(c.m, k)
		}
	}
}
