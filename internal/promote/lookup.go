package promote

import (
	"context"
	"sync"
	"time"
)

type entry[V any] struct {
	value V
	good  bool
	err   error
	until time.Time
	used  uint64
}

func (e *entry[V]) fresh(now time.Time) bool {
	return e.until.IsZero() || now.Before(e.until)
}

type flight[V any] struct {
	done  chan struct{}
	value V
	err   error
}

type lookupCache[K comparable, V any] struct {
	limit   int
	timeout time.Duration
	retry   time.Duration
	now     func() time.Time
	stale   func(key K, err error)

	mu      sync.Mutex
	seq     uint64
	entries map[K]*entry[V]
	calls   map[K]*flight[V]
}

func newLookupCache[K comparable, V any](limit int, timeout, retry time.Duration, now func() time.Time, stale func(K, error)) *lookupCache[K, V] {
	return &lookupCache[K, V]{
		limit: max(limit, 1), timeout: timeout, retry: retry, now: now, stale: stale,
		entries: map[K]*entry[V]{}, calls: map[K]*flight[V]{},
	}
}

func (c *lookupCache[K, V]) get(ctx context.Context, key K, fetch func(context.Context) (V, time.Duration, error)) (V, error) {
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && e.fresh(c.now()) {
		c.seq++
		e.used = c.seq
		c.mu.Unlock()
		return e.value, e.err
	}
	f, ok := c.calls[key]
	if !ok {
		f = &flight[V]{done: make(chan struct{})}
		c.calls[key] = f
		go c.run(context.WithoutCancel(ctx), key, f, fetch)
	}
	c.mu.Unlock()

	select {
	case <-f.done:
		return f.value, f.err
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	}
}

func (c *lookupCache[K, V]) run(ctx context.Context, key K, f *flight[V], fetch func(context.Context) (V, time.Duration, error)) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	value, ttl, err := fetch(ctx)

	c.mu.Lock()
	now := c.now()
	e := &entry[V]{value: value, good: err == nil, err: err, until: now.Add(c.retry)}
	prev, had := c.entries[key]
	switch {
	case err == nil && ttl == 0:
		e.until = time.Time{}
	case err == nil:
		e.until = now.Add(ttl)
	case had && prev.good:
		e.value, e.good, e.err = prev.value, true, nil
	}
	if !had && len(c.entries) >= c.limit {
		delete(c.entries, c.victimLocked())
	}
	c.seq++
	e.used = c.seq
	c.entries[key] = e
	delete(c.calls, key)
	f.value, f.err = e.value, e.err
	c.mu.Unlock()

	if err != nil && e.good && c.stale != nil {
		c.stale(key, err)
	}
	close(f.done)
}

func (c *lookupCache[K, V]) victimLocked() K {
	var victim K
	var victimUsed uint64
	victimDisposable, found := false, false
	for k, e := range c.entries {
		disposable := !e.until.IsZero()
		better := !found || (disposable && !victimDisposable) || (disposable == victimDisposable && e.used < victimUsed)
		if better {
			victim, victimUsed, victimDisposable, found = k, e.used, disposable, true
		}
	}
	return victim
}
