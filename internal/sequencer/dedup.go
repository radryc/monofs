package sequencer

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// dedupEntry is one in-flight or completed request id.
type dedupEntry struct {
	done      chan struct{}
	result    PushResult
	err       error
	created   time.Time
	completed bool
}

// dedupCache coalesces concurrent retries and remembers successful results for
// a bounded time. Failed requests are removed so a corrected retry can run.
type dedupCache struct {
	mu      sync.Mutex
	entries map[string]*dedupEntry
	order   []string
	ttl     time.Duration
	max     int
	now     func() time.Time
}

func newDedupCache(ttl time.Duration, max int, now func() time.Time) *dedupCache {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if max <= 0 {
		max = 100_000
	}
	if now == nil {
		now = time.Now
	}
	return &dedupCache{
		entries: make(map[string]*dedupEntry, 1024),
		ttl:     ttl,
		max:     max,
		now:     now,
	}
}

// claim returns the entry for key plus whether the caller is the owner. An
// owner must call finish. Non-owners wait on done.
func (d *dedupCache) claim(key string) (*dedupEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.evictLocked()
	if e, ok := d.entries[key]; ok {
		return e, false
	}
	e := &dedupEntry{done: make(chan struct{}), created: d.now()}
	d.entries[key] = e
	d.order = append(d.order, key)
	return e, true
}

func (d *dedupCache) finish(key string, result PushResult, err error, keep bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.entries[key]
	if !ok {
		return
	}
	e.result = result
	e.err = err
	e.completed = true
	if !keep {
		delete(d.entries, key)
	}
	close(e.done)
}

func (d *dedupCache) evictLocked() {
	now := d.now()
	cutoff := now.Add(-d.ttl)
	for len(d.order) > 0 {
		key := d.order[0]
		e, ok := d.entries[key]
		if !ok {
			d.order = d.order[1:]
			continue
		}
		if !e.completed || e.created.After(cutoff) {
			break
		}
		delete(d.entries, key)
		d.order = d.order[1:]
	}
	for len(d.entries) > d.max && len(d.order) > 0 {
		key := d.order[0]
		d.order = d.order[1:]
		delete(d.entries, key)
	}
}

func newRequestID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(buf[:])
}
