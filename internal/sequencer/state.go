package sequencer

import "sync"

// repoKey identifies an independent commit history.
type repoKey struct {
	repo   string
	branch string
}

// versionEntry is a FIFO entry used only to bound the version index. It is not
// the authoritative conflict oracle: pruning an entry raises the state's
// minTracked floor so an old base is rejected rather than mis-compared.
type versionEntry struct {
	path string
	gen  uint64
}

// repoState is the OCC state for one (repo, branch).
type repoState struct {
	mu sync.Mutex

	head       uint64
	fence      uint64
	minTracked uint64
	versions   map[string]uint64

	// ring is a FIFO of version insertions. ringHead is the oldest entry and
	// ringLen is the number of live entries.
	ring     []versionEntry
	ringHead int
	ringLen  int

	// reserved maps a path to the in-flight reservation id. A reservation
	// makes a concurrent push to the same path conflict until the WAL batch is
	// published or fails.
	reserved    map[string]uint64
	nextReserve uint64

	store *stateStore
}

func newRepoState(head, minTracked uint64, maxTracked int, store *stateStore) *repoState {
	return &repoState{
		head:       head,
		minTracked: minTracked,
		versions:   make(map[string]uint64, 1024),
		ring:       make([]versionEntry, maxTracked),
		reserved:   make(map[string]uint64),
		store:      store,
	}
}

// checkAndReserve performs the OCC check and reserves every path. It must be
// called with mu held.
func (st *repoState) checkAndReserve(base uint64, deltas []PathDelta) (uint64, []string, error) {
	if base < st.minTracked {
		return 0, nil, ErrBaseTooOld
	}
	if base > st.head {
		return 0, nil, ErrInvalidBase
	}
	var conflicts []string
	for _, d := range deltas {
		if last, ok := st.versions[d.CanonicalPath]; ok && last > base {
			conflicts = append(conflicts, d.CanonicalPath)
			continue
		}
		if _, ok := st.reserved[d.CanonicalPath]; ok {
			conflicts = append(conflicts, d.CanonicalPath)
		}
	}
	if len(conflicts) > 0 {
		return 0, conflicts, ErrConflict
	}
	st.nextReserve++
	res := st.nextReserve
	for _, d := range deltas {
		st.reserved[d.CanonicalPath] = res
	}
	return res, nil, nil
}

// releaseReservation removes the reservation if it is still ours.
func (st *repoState) releaseReservation(res uint64) {
	for path, id := range st.reserved {
		if id == res {
			delete(st.reserved, path)
		}
	}
}

// evictOldestLocked removes the oldest ring entry. The path is deleted only if
// this entry is still the current version; a later commit to the same path
// must survive pruning. Evicting a live version raises minTracked so an old
// base is rejected instead of being silently accepted.
func (st *repoState) evictOldestLocked() {
	if st.ringLen == 0 || len(st.ring) == 0 {
		return
	}
	old := st.ring[st.ringHead]
	st.ringHead = (st.ringHead + 1) % len(st.ring)
	st.ringLen--
	if current, ok := st.versions[old.path]; ok && current == old.gen {
		delete(st.versions, old.path)
		if st.store != nil {
			st.store.entries.Add(-1)
		}
		if old.gen > st.minTracked {
			st.minTracked = old.gen
		}
	}
}

// pruneLocked evicts up to n oldest entries.
func (st *repoState) pruneLocked(n int) {
	for i := 0; i < n && st.ringLen > 0; i++ {
		st.evictOldestLocked()
	}
}

// publish applies a durable commit: head advances, versions update, the
// pruning ring grows, and the reservation is released.
func (st *repoState) publish(gen, res uint64, deltas []PathDelta) {
	if gen > st.head {
		st.head = gen
	}
	for _, d := range deltas {
		if _, exists := st.versions[d.CanonicalPath]; !exists && st.store != nil {
			st.store.entries.Add(1)
		}
		st.versions[d.CanonicalPath] = gen
		if len(st.ring) == 0 {
			continue
		}
		if st.ringLen == len(st.ring) {
			st.evictOldestLocked()
		}
		idx := (st.ringHead + st.ringLen) % len(st.ring)
		st.ring[idx] = versionEntry{path: d.CanonicalPath, gen: gen}
		st.ringLen++
	}
	st.releaseReservation(res)
}

// stateStore shards repoState maps to avoid a single global lock at high repo
// counts. A shard lock protects only the shard's map, never repoState.mu.
type stateStore struct {
	shards [64]stateShard
	// entries is the total tracked path versions across all repos. It is a
	// soft budget; when exceeded, maybeCompact prunes each ring.
	entries atomicInt64
	budget  int64
}

type stateShard struct {
	mu    sync.Mutex
	repos map[repoKey]*repoState
}

func newStateStore(budget int64) *stateStore {
	s := &stateStore{budget: budget}
	for i := range s.shards {
		s.shards[i].repos = make(map[repoKey]*repoState)
	}
	return s
}

func (s *stateStore) shard(key repoKey) *stateShard {
	// FNV-1a over repo and branch.
	var h uint32 = 2166136261
	for i := 0; i < len(key.repo); i++ {
		h ^= uint32(key.repo[i])
		h *= 16777619
	}
	h ^= 0xff
	h *= 16777619
	for i := 0; i < len(key.branch); i++ {
		h ^= uint32(key.branch[i])
		h *= 16777619
	}
	return &s.shards[h%uint32(len(s.shards))]
}

func (s *stateStore) get(key repoKey) *repoState {
	sh := s.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.repos[key]
}

func (s *stateStore) getOrCreate(key repoKey, head, minTracked uint64, maxTracked int) *repoState {
	sh := s.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	st := sh.repos[key]
	if st == nil {
		st = newRepoState(head, minTracked, maxTracked, s)
		sh.repos[key] = st
	}
	return st
}

// maybeCompact reduces total memory when the soft budget is exceeded. It
// prunes the oldest quarter of each ring, which raises per-repo floors (old
// bases are rejected) but never loses a conflict. Called outside repoState.mu.
func (s *stateStore) maybeCompact() {
	if s.budget <= 0 || s.entries.Load() <= s.budget {
		return
	}
	for pass := 0; pass < 4; pass++ {
		var removed int64
		for i := range s.shards {
			sh := &s.shards[i]
			sh.mu.Lock()
			states := make([]*repoState, 0, len(sh.repos))
			for _, st := range sh.repos {
				states = append(states, st)
			}
			sh.mu.Unlock()

			for _, st := range states {
				st.mu.Lock()
				n := st.ringLen / 4
				if n < 1 && st.ringLen > 0 {
					n = 1
				}
				before := st.ringLen
				st.pruneLocked(n)
				removed += int64(before - st.ringLen)
				st.mu.Unlock()
			}
		}
		if removed == 0 || s.entries.Load() <= s.budget {
			return
		}
	}
}

// atomicInt64 is a tiny alias so state.go stays dependency-free.
type atomicInt64 struct {
	mu sync.Mutex
	v  int64
}

func (a *atomicInt64) Add(delta int64) {
	a.mu.Lock()
	a.v += delta
	a.mu.Unlock()
}

func (a *atomicInt64) Load() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.v
}
