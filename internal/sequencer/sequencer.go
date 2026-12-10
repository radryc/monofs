package sequencer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/radryc/monofs/internal/pqcrypto"
)

// PushResult is the outcome of a PushIntent.
type PushResult struct {
	Accepted            bool
	CommittedGeneration uint64
	HeadGeneration      uint64
	ConflictingPaths    []string
	Duplicate           bool
}

// Config configures a Sequencer.
type Config struct {
	// MaxTrackedPaths bounds the per-(repo, branch) version index. Pruning
	// raises a floor; older bases are rejected with ErrBaseTooOld.
	MaxTrackedPaths int
	// MaxTrackedPathsTotal is the process-wide soft budget. When exceeded,
	// every state prunes its oldest entries (raising floors) until the budget
	// is met. This prevents 50k repos x 20k paths from exhausting memory.
	MaxTrackedPathsTotal int64
	// RecoveryWindow is how many trailing generations are reloaded into the
	// version index at startup (when the WAL implements VersionLoader).
	RecoveryWindow uint64

	// GroupCommitLinger is how long the first request in a batch waits for
	// company. MaxGroupCommitSize and MaxBatchBytes cap a batch.
	GroupCommitLinger  time.Duration
	MaxGroupCommitSize int
	MaxBatchBytes      int

	// WALFlushTimeout bounds a single AppendBatch call.
	WALFlushTimeout time.Duration
	// WALRetries is the number of retries after the first append failure.
	WALRetries int

	WAL   WALStore
	Lease Lease

	// Verifier verifies hybrid intent signatures. When nil, signatures are
	// only required if RequireSignature is set.
	Verifier *pqcrypto.Verifier
	// RequireSignature rejects unsigned intents.
	RequireSignature bool
	// RequireRequestID rejects intents without an idempotency key.
	RequireRequestID bool

	// DedupTTL and DedupMaxEntries bound the request-id cache.
	DedupTTL        time.Duration
	DedupMaxEntries int

	// OnCommit is called from the commit worker after durability. It must not
	// block; the packer adapter uses a non-blocking enqueue.
	OnCommit CommitCallback

	// Now supplies timestamps for tests.
	Now func() time.Time
}

func (c *Config) applyDefaults() {
	if c.MaxTrackedPaths <= 0 {
		c.MaxTrackedPaths = 20_000
	}
	if c.MaxTrackedPathsTotal <= 0 {
		c.MaxTrackedPathsTotal = 2_000_000
	}
	if c.RecoveryWindow == 0 {
		c.RecoveryWindow = 20_000
	}
	if c.GroupCommitLinger <= 0 {
		c.GroupCommitLinger = 5 * time.Millisecond
	}
	if c.MaxGroupCommitSize <= 0 {
		c.MaxGroupCommitSize = 256
	}
	if c.MaxBatchBytes <= 0 {
		c.MaxBatchBytes = 8 << 20
	}
	if c.WALFlushTimeout <= 0 {
		c.WALFlushTimeout = 15 * time.Second
	}
	if c.WALRetries < 0 {
		c.WALRetries = 0
	}
	if c.WALRetries == 0 {
		c.WALRetries = 3
	}
	if c.Lease == nil {
		c.Lease = NopLease{}
	}
	if c.DedupTTL <= 0 {
		c.DedupTTL = 10 * time.Minute
	}
	if c.DedupMaxEntries <= 0 {
		c.DedupMaxEntries = 100_000
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Sequencer owns generation assignment and OCC conflict detection.
type Sequencer struct {
	cfg    Config
	states *stateStore
	dedup  *dedupCache

	walCh     chan *walWork
	stopCh    chan struct{}
	doneCh    chan struct{}
	sendMu    sync.Mutex
	inflight  atomic.Int64
	closeOnce sync.Once
	closed    atomic.Bool
	wg        sync.WaitGroup
}

// New creates a sequencer and recovers heads from the WAL. A WAL is required:
// a non-durable sequencer would expose generations that do not exist on disk.
func New(cfg Config) (*Sequencer, error) {
	cfg.applyDefaults()
	if cfg.WAL == nil {
		return nil, ErrNoWAL
	}
	s := &Sequencer{
		cfg:    cfg,
		states: newStateStore(cfg.MaxTrackedPathsTotal),
		dedup:  newDedupCache(cfg.DedupTTL, cfg.DedupMaxEntries, cfg.Now),
		walCh:  make(chan *walWork, 4096),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	if err := s.recover(context.Background()); err != nil {
		return nil, err
	}
	s.wg.Add(1)
	go s.run()
	return s, nil
}

func (s *Sequencer) recover(ctx context.Context) error {
	heads, err := s.cfg.WAL.Recover(ctx)
	if err != nil {
		return fmt.Errorf("sequencer: recover heads: %w", err)
	}
	loader, canLoad := s.cfg.WAL.(VersionLoader)
	for _, head := range heads {
		if strings.TrimSpace(head.RepoID) == "" || strings.TrimSpace(head.Branch) == "" {
			continue
		}
		key := repoKey{repo: head.RepoID, branch: head.Branch}
		from := uint64(0)
		if head.Generation > s.cfg.RecoveryWindow {
			from = head.Generation - s.cfg.RecoveryWindow
		}
		versions := map[string]uint64(nil)
		minTracked := head.Generation
		if canLoad && head.Generation > 0 {
			versions, err = loader.LoadVersions(ctx, head.RepoID, head.Branch, from, head.Generation)
			if err != nil {
				return fmt.Errorf("sequencer: load versions for %s/%s: %w", head.RepoID, head.Branch, err)
			}
			minTracked = from
		}
		st := s.states.getOrCreate(key, head.Generation, minTracked, s.cfg.MaxTrackedPaths)
		st.mu.Lock()
		st.head = head.Generation
		st.fence = head.Fence
		if versions != nil {
			// Populate the index and the pruning ring in generation order so
			// subsequent pruning preserves the same floor semantics.
			ordered := make([]versionEntry, 0, len(versions))
			for path, gen := range versions {
				ordered = append(ordered, versionEntry{path: path, gen: gen})
			}
			sortVersionEntries(ordered)
			for _, entry := range ordered {
				if _, exists := st.versions[entry.path]; !exists {
					st.store.entries.Add(1)
				}
				st.versions[entry.path] = entry.gen
				if len(st.ring) == 0 {
					continue
				}
				if st.ringLen < len(st.ring) {
					idx := (st.ringHead + st.ringLen) % len(st.ring)
					st.ring[idx] = entry
					st.ringLen++
				}
			}
		}
		st.mu.Unlock()
		sequencerGenerationGauge.WithLabelValues(head.RepoID, head.Branch).Set(float64(head.Generation))
	}
	sequencerTrackedVersions.Set(float64(s.states.entries.Load()))
	return nil
}

func sortVersionEntries(entries []versionEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].gen != entries[j].gen {
			return entries[i].gen < entries[j].gen
		}
		return entries[i].path < entries[j].path
	})
}

// Push validates, verifies, checks OCC, and waits for group-commit durability.
func (s *Sequencer) Push(ctx context.Context, intent *PushIntent) (PushResult, error) {
	if s == nil || s.closed.Load() {
		return PushResult{}, ErrClosed
	}
	if err := intent.Validate(); err != nil {
		sequencerPushesTotal.WithLabelValues("invalid").Inc()
		return PushResult{}, err
	}
	if s.cfg.RequireRequestID && intent.RequestID == "" {
		sequencerPushesTotal.WithLabelValues("invalid").Inc()
		return PushResult{}, fmt.Errorf("%w: request_id is required", ErrInvalidIntent)
	}
	if s.cfg.Verifier != nil {
		if intent.Signature == nil {
			sequencerPushesTotal.WithLabelValues("unauthenticated").Inc()
			return PushResult{}, pqcrypto.ErrMissingSignature
		}
		start := time.Now()
		if err := s.cfg.Verifier.Verify(SigningDomain, intent.SigningDigest(), intent.Signature); err != nil {
			sequencerVerifyDuration.Observe(time.Since(start).Seconds())
			sequencerPushesTotal.WithLabelValues("unauthenticated").Inc()
			return PushResult{}, err
		}
		sequencerVerifyDuration.Observe(time.Since(start).Seconds())
	} else if s.cfg.RequireSignature {
		sequencerPushesTotal.WithLabelValues("unauthenticated").Inc()
		return PushResult{}, fmt.Errorf("%w: no verifier configured", pqcrypto.ErrMissingSignature)
	}

	dedupKey := ""
	var dedup *dedupEntry
	if intent.RequestID != "" {
		dedupKey = intent.RepoID + "\x00" + intent.Branch + "\x00" + intent.RequestID
		entry, owner := s.dedup.claim(dedupKey)
		if !owner {
			select {
			case <-entry.done:
				return entry.result, entry.err
			case <-ctx.Done():
				return PushResult{}, ctx.Err()
			}
		}
		dedup = entry
	} else if s.cfg.RequireSignature {
		return PushResult{}, fmt.Errorf("%w: signed intents require request_id", ErrInvalidIntent)
	}

	key := repoKey{repo: intent.RepoID, branch: intent.Branch}
	st := s.states.getOrCreate(key, 0, 0, s.cfg.MaxTrackedPaths)

	st.mu.Lock()
	res, conflicts, err := st.checkAndReserve(intent.BaseGeneration, intent.Deltas)
	head := st.head
	st.mu.Unlock()
	if err != nil {
		result := PushResult{
			Accepted:         false,
			HeadGeneration:   head,
			ConflictingPaths: conflicts,
		}
		switch {
		case errors.Is(err, ErrConflict):
			sequencerConflictsTotal.Inc()
			sequencerPushesTotal.WithLabelValues("conflict").Inc()
		case errors.Is(err, ErrBaseTooOld), errors.Is(err, ErrInvalidBase):
			sequencerPushesTotal.WithLabelValues("base_rejected").Inc()
		default:
			sequencerPushesTotal.WithLabelValues("error").Inc()
		}
		if dedupKey != "" {
			s.dedup.finish(dedupKey, result, err, false)
		}
		return result, err
	}

	work := &walWork{
		intent:   intent,
		res:      res,
		enqueue:  s.cfg.Now(),
		done:     make(chan workResult, 1),
		dedupKey: dedupKey,
	}

	// Registration is serialized with Close. Once registered, the worker will
	// drain this request even after stopCh closes (inflight > 0), so a send
	// can never land in a channel whose worker has already exited.
	s.sendMu.Lock()
	if s.closed.Load() {
		s.sendMu.Unlock()
		st.mu.Lock()
		st.releaseReservation(res)
		st.mu.Unlock()
		if dedupKey != "" {
			s.dedup.finish(dedupKey, PushResult{}, ErrClosed, false)
		}
		return PushResult{}, ErrClosed
	}
	s.inflight.Add(1)
	sequencerInflight.Set(float64(s.inflight.Load()))
	s.sendMu.Unlock()

	select {
	case s.walCh <- work:
		s.inflight.Add(-1)
		sequencerInflight.Set(float64(s.inflight.Load()))
		sequencerQueueDepth.Set(float64(len(s.walCh)))
	case <-ctx.Done():
		s.inflight.Add(-1)
		sequencerInflight.Set(float64(s.inflight.Load()))
		// The send did not happen, so the reservation can be released and the
		// request retried.
		st.mu.Lock()
		st.releaseReservation(res)
		st.mu.Unlock()
		if dedupKey != "" {
			s.dedup.finish(dedupKey, PushResult{}, ctx.Err(), false)
		}
		return PushResult{}, ctx.Err()
	case <-s.stopCh:
		s.inflight.Add(-1)
		sequencerInflight.Set(float64(s.inflight.Load()))
		st.mu.Lock()
		st.releaseReservation(res)
		st.mu.Unlock()
		if dedupKey != "" {
			s.dedup.finish(dedupKey, PushResult{}, ErrClosed, false)
		}
		return PushResult{}, ErrClosed
	}

	if dedup != nil {
		select {
		case <-dedup.done:
			return dedup.result, dedup.err
		case <-ctx.Done():
			return PushResult{}, ctx.Err()
		}
	}

	select {
	case result := <-work.done:
		if result.err != nil {
			return PushResult{}, result.err
		}
		return PushResult{
			Accepted:            true,
			CommittedGeneration: result.generation,
			HeadGeneration:      result.generation,
		}, nil
	case <-ctx.Done():
		return PushResult{}, ctx.Err()
	}
}

// Close drains pending work and stops the commit worker.
func (s *Sequencer) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.sendMu.Lock()
		s.closed.Store(true)
		close(s.stopCh)
		s.sendMu.Unlock()
		s.wg.Wait()
	})
	return nil
}

func (s *Sequencer) run() {
	defer s.wg.Done()
	defer close(s.doneCh)

	batch := &walBatch{works: make([]*walWork, 0, s.cfg.MaxGroupCommitSize)}
	timer := time.NewTimer(s.cfg.GroupCommitLinger)
	if !timer.Stop() {
		<-timer.C
	}
	var timerCh <-chan time.Time

	resetTimer := func() {
		if timerCh != nil {
			return
		}
		timer.Reset(s.cfg.GroupCommitLinger)
		timerCh = timer.C
	}
	stopTimer := func() {
		if timerCh == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerCh = nil
	}
	flush := func() {
		if len(batch.works) == 0 {
			return
		}
		s.flush(batch)
		batch.reset()
		stopTimer()
	}

	drainOnce := func() bool {
		drained := false
		for {
			select {
			case w := <-s.walCh:
				s.addToBatch(batch, w)
				drained = true
				if len(batch.works) >= s.cfg.MaxGroupCommitSize || batch.bytes >= s.cfg.MaxBatchBytes {
					s.flush(batch)
					batch.reset()
					stopTimer()
				}
			default:
				return drained
			}
		}
	}

	for {
		select {
		case <-s.stopCh:
			// Drain until every registered sender has either delivered or
			// observed stopCh, then flush the remainder. New senders cannot
			// register once closed is set.
			for {
				drainOnce()
				if s.inflight.Load() == 0 {
					if !drainOnce() && s.inflight.Load() == 0 {
						flush()
						return
					}
				}
				time.Sleep(time.Millisecond)
			}
		case w := <-s.walCh:
			if len(batch.works) == 0 {
				batch.oldest = w.enqueue
				resetTimer()
			}
			s.addToBatch(batch, w)
			if len(batch.works) >= s.cfg.MaxGroupCommitSize || batch.bytes >= s.cfg.MaxBatchBytes {
				flush()
			}
		case <-timerCh:
			timerCh = nil
			flush()
		}
	}
}

func (s *Sequencer) addToBatch(batch *walBatch, w *walWork) {
	batch.works = append(batch.works, w)
	batch.bytes += intentSize(w.intent)
}

func intentSize(intent *PushIntent) int {
	n := 64 + len(intent.RepoID) + len(intent.Branch) + len(intent.Author) + len(intent.PrincipalID) + len(intent.MetadataHash)
	for _, d := range intent.Deltas {
		n += 48 + len(d.CanonicalPath) + len(d.BlobDigest)
	}
	return n
}

func (s *Sequencer) flush(batch *walBatch) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.WALFlushTimeout)
	defer cancel()

	fence, err := s.cfg.Lease.Fence(ctx)
	if err != nil {
		s.failBatch(batch, fmt.Errorf("%w: %v", ErrNotLeader, err))
		return
	}

	records := make([]*CommitRecord, 0, len(batch.works))
	next := make(map[repoKey]uint64, len(batch.works))
	for _, w := range batch.works {
		key := repoKey{repo: w.intent.RepoID, branch: w.intent.Branch}
		gen, ok := next[key]
		if !ok {
			st := s.states.getOrCreate(key, 0, 0, s.cfg.MaxTrackedPaths)
			st.mu.Lock()
			if fence < st.fence {
				currentFence := st.fence
				st.mu.Unlock()
				s.failBatch(batch, fmt.Errorf("%w: fence %d < %d", ErrNotLeader, fence, currentFence))
				return
			}
			gen = st.head + 1
			st.mu.Unlock()
		}
		next[key] = gen + 1
		records = append(records, &CommitRecord{
			RequestID:      w.intent.RequestID,
			RepoID:         w.intent.RepoID,
			Branch:         w.intent.Branch,
			Generation:     gen,
			Fence:          fence,
			BaseGeneration: w.intent.BaseGeneration,
			Author:         w.intent.Author,
			PrincipalID:    w.intent.PrincipalID,
			TimestampNS:    w.intent.TimestampNS,
			MetadataHash:   append([]byte(nil), w.intent.MetadataHash...),
			Deltas:         append([]PathDelta(nil), w.intent.Deltas...),
			Signature:      w.intent.Signature,
		})
	}

	sequencerBatchSize.Observe(float64(len(records)))
	flushStart := time.Now()
	err = s.appendWithRetry(ctx, records)
	sequencerWALFlushDuration.Observe(time.Since(flushStart).Seconds())
	if err != nil {
		sequencerErrorsTotal.WithLabelValues("wal").Inc()
		s.failBatch(batch, err)
		return
	}

	for i, w := range batch.works {
		rec := records[i]
		key := repoKey{repo: rec.RepoID, branch: rec.Branch}
		st := s.states.getOrCreate(key, 0, 0, s.cfg.MaxTrackedPaths)
		st.mu.Lock()
		st.fence = fence
		st.publish(rec.Generation, w.res, rec.Deltas)
		head := st.head
		st.mu.Unlock()

		result := workResult{generation: rec.Generation, fence: fence}
		select {
		case w.done <- result:
		default:
		}
		if w.dedupKey != "" {
			s.dedup.finish(w.dedupKey, PushResult{
				Accepted:            true,
				CommittedGeneration: rec.Generation,
				HeadGeneration:      head,
			}, nil, true)
		}
		sequencerGenerationGauge.WithLabelValues(rec.RepoID, rec.Branch).Set(float64(head))
		sequencerPushesTotal.WithLabelValues("ok").Inc()
		s.states.maybeCompact()
		sequencerTrackedVersions.Set(float64(s.states.entries.Load()))
		if s.cfg.OnCommit != nil {
			func(event CommitEvent) {
				defer func() { _ = recover() }()
				s.cfg.OnCommit(event)
			}(CommitEvent{
				RepoID:      rec.RepoID,
				Branch:      rec.Branch,
				Generation:  rec.Generation,
				Fence:       fence,
				RequestID:   rec.RequestID,
				TimestampNS: rec.TimestampNS,
				Deltas:      rec.Deltas,
			})
		}
	}
}

func (s *Sequencer) appendWithRetry(ctx context.Context, records []*CommitRecord) error {
	var lastErr error
	backoff := 10 * time.Millisecond
	for attempt := 0; attempt <= s.cfg.WALRetries; attempt++ {
		if err := s.cfg.WAL.AppendBatch(ctx, records); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if attempt == s.cfg.WALRetries {
			break
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		case <-s.stopCh:
			return ErrClosed
		}
		if backoff < time.Second {
			backoff *= 2
		}
	}
	return fmt.Errorf("sequencer: WAL append: %w", lastErr)
}

func (s *Sequencer) failBatch(batch *walBatch, err error) {
	for _, w := range batch.works {
		key := repoKey{repo: w.intent.RepoID, branch: w.intent.Branch}
		st := s.states.get(key)
		if st != nil {
			st.mu.Lock()
			st.releaseReservation(w.res)
			st.mu.Unlock()
		}
		select {
		case w.done <- workResult{err: err}:
		default:
		}
		if w.dedupKey != "" {
			s.dedup.finish(w.dedupKey, PushResult{}, err, false)
		}
	}
}

// Head returns the committed head for a repository branch.
func (s *Sequencer) Head(repoID, branch string) (uint64, bool) {
	if s == nil {
		return 0, false
	}
	st := s.states.get(repoKey{repo: repoID, branch: branch})
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.head, true
}
