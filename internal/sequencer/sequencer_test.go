package sequencer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/pqcrypto"
)

type memWAL struct {
	mu       sync.Mutex
	heads    map[repoKey]Head
	records  []*CommitRecord
	failNext int
	failErr  error
	delay    time.Duration
	batches  int
}

func newMemWAL() *memWAL {
	return &memWAL{heads: make(map[repoKey]Head)}
}

func (w *memWAL) AppendBatch(ctx context.Context, recs []*CommitRecord) error {
	if w.delay > 0 {
		select {
		case <-time.After(w.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failNext > 0 {
		w.failNext--
		if w.failErr == nil {
			return errors.New("injected wal failure")
		}
		return w.failErr
	}
	w.batches++
	for _, rec := range recs {
		key := repoKey{repo: rec.RepoID, branch: rec.Branch}
		h := w.heads[key]
		if rec.Generation != h.Generation+1 {
			return fmt.Errorf("non-contiguous generation %d after %d", rec.Generation, h.Generation)
		}
		h = Head{RepoID: rec.RepoID, Branch: rec.Branch, Generation: rec.Generation, Fence: rec.Fence}
		w.heads[key] = h
		w.records = append(w.records, rec)
	}
	return nil
}

func (w *memWAL) Recover(context.Context) ([]Head, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]Head, 0, len(w.heads))
	for _, h := range w.heads {
		out = append(out, h)
	}
	return out, nil
}

func (w *memWAL) LoadVersions(_ context.Context, repo, branch string, from, to uint64) (map[string]uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]uint64)
	for _, rec := range w.records {
		if rec.RepoID != repo || rec.Branch != branch {
			continue
		}
		if rec.Generation < from || rec.Generation > to {
			continue
		}
		for _, d := range rec.Deltas {
			out[d.CanonicalPath] = rec.Generation
		}
	}
	return out, nil
}

func (w *memWAL) setFailNext(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failNext = n
}

type fixedLease uint64

func (l fixedLease) Fence(context.Context) (uint64, error) { return uint64(l), nil }

func testIntent(id, repo, branch, path string, base uint64) *PushIntent {
	return &PushIntent{
		RequestID:      id,
		RepoID:         repo,
		Branch:         branch,
		BaseGeneration: base,
		Author:         "test",
		PrincipalID:    "principal",
		TimestampNS:    time.Now().UnixNano(),
		Deltas: []PathDelta{{
			CanonicalPath: path,
			Op:            DeltaModify,
			BlobDigest:    "sha3-256:" + path,
			Mode:          0o644,
			Size:          1,
		}},
	}
}

func newTestSequencer(t *testing.T, wal WALStore, mutate func(*Config)) *Sequencer {
	t.Helper()
	cfg := Config{
		WAL:               wal,
		GroupCommitLinger: time.Millisecond,
		WALRetries:        2,
		MaxTrackedPaths:   64,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	seq, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seq.Close() })
	return seq
}

func TestSequencerAssignsGenerations(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, nil)

	res, err := seq.Push(context.Background(), testIntent("r1", "repo", "main", "a", 0))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Accepted || res.CommittedGeneration != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	res, err = seq.Push(context.Background(), testIntent("r2", "repo", "main", "b", 1))
	if err != nil {
		t.Fatal(err)
	}
	if res.CommittedGeneration != 2 {
		t.Fatalf("generation = %d, want 2", res.CommittedGeneration)
	}
	if head, ok := seq.Head("repo", "main"); !ok || head != 2 {
		t.Fatalf("head = %d,%v, want 2", head, ok)
	}
}

func TestSequencerDisjointStaleBaseSucceeds(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, nil)
	if _, err := seq.Push(context.Background(), testIntent("r1", "repo", "main", "a", 0)); err != nil {
		t.Fatal(err)
	}
	res, err := seq.Push(context.Background(), testIntent("r2", "repo", "main", "b", 0))
	if err != nil {
		t.Fatalf("disjoint stale base should succeed: %v", err)
	}
	if res.CommittedGeneration != 2 {
		t.Fatalf("generation = %d, want 2", res.CommittedGeneration)
	}
}

func TestSequencerOverlappingStaleBaseConflicts(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, nil)
	if _, err := seq.Push(context.Background(), testIntent("r1", "repo", "main", "a", 0)); err != nil {
		t.Fatal(err)
	}
	res, err := seq.Push(context.Background(), testIntent("r2", "repo", "main", "a", 0))
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}
	if res.Accepted || len(res.ConflictingPaths) != 1 || res.ConflictingPaths[0] != "a" {
		t.Fatalf("unexpected conflict result: %+v", res)
	}
}

func TestSequencerBaseTooOldAfterPrune(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, func(c *Config) { c.MaxTrackedPaths = 4 })
	for i := 0; i < 12; i++ {
		if _, err := seq.Push(context.Background(), testIntent(fmt.Sprintf("r%d", i), "repo", "main", fmt.Sprintf("p%d", i), uint64(i))); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	_, err := seq.Push(context.Background(), testIntent("old", "repo", "main", "new", 0))
	if !errors.Is(err, ErrBaseTooOld) {
		t.Fatalf("expected ErrBaseTooOld, got %v", err)
	}
}

func TestSequencerIdempotentRequestID(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, func(c *Config) { c.RequireRequestID = true })
	intent := testIntent("same", "repo", "main", "a", 0)
	first, err := seq.Push(context.Background(), intent)
	if err != nil {
		t.Fatal(err)
	}
	second, err := seq.Push(context.Background(), intent)
	if err != nil {
		t.Fatal(err)
	}
	if first.CommittedGeneration != second.CommittedGeneration {
		t.Fatalf("replay generation %d != %d", second.CommittedGeneration, first.CommittedGeneration)
	}
	wal.mu.Lock()
	defer wal.mu.Unlock()
	if len(wal.records) != 1 {
		t.Fatalf("duplicate commit recorded: %d records", len(wal.records))
	}
}

func TestSequencerWALFailureDoesNotAdvanceHead(t *testing.T) {
	wal := newMemWAL()
	wal.setFailNext(100)
	seq := newTestSequencer(t, wal, func(c *Config) { c.WALRetries = 1 })
	_, err := seq.Push(context.Background(), testIntent("r1", "repo", "main", "a", 0))
	if err == nil {
		t.Fatal("expected WAL failure")
	}
	if head, ok := seq.Head("repo", "main"); ok && head != 0 {
		t.Fatalf("head advanced after failed WAL: %d", head)
	}
	wal.setFailNext(0)
	res, err := seq.Push(context.Background(), testIntent("r1", "repo", "main", "a", 0))
	if err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if res.CommittedGeneration != 1 {
		t.Fatalf("generation = %d, want 1", res.CommittedGeneration)
	}
}

func TestSequencerConcurrentDisjoint(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, nil)
	const n = 100
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := seq.Push(context.Background(), testIntent(fmt.Sprintf("r%d", i), "repo", "main", fmt.Sprintf("p%d", i), 0))
			if err != nil {
				errs <- err
				return
			}
			if res.CommittedGeneration == 0 {
				errs <- fmt.Errorf("zero generation")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if head, _ := seq.Head("repo", "main"); head != n {
		t.Fatalf("head = %d, want %d", head, n)
	}
}

func TestSequencerConcurrentSamePath(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, nil)
	const n = 20
	var wg sync.WaitGroup
	successes := 0
	conflicts := 0
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := seq.Push(context.Background(), testIntent(fmt.Sprintf("r%d", i), "repo", "main", "hot", 0))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case errors.Is(err, ErrConflict):
				conflicts++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if successes != 1 || conflicts != n-1 {
		t.Fatalf("successes=%d conflicts=%d, want 1/%d", successes, conflicts, n-1)
	}
}

func TestSequencerBranchIsolation(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, nil)
	if _, err := seq.Push(context.Background(), testIntent("m1", "repo", "main", "a", 0)); err != nil {
		t.Fatal(err)
	}
	res, err := seq.Push(context.Background(), testIntent("f1", "repo", "feature", "a", 0))
	if err != nil {
		t.Fatalf("branch should be independent: %v", err)
	}
	if res.CommittedGeneration != 1 {
		t.Fatalf("feature generation = %d, want 1", res.CommittedGeneration)
	}
}

func TestSequencerRecoverAndFence(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, nil)
	if _, err := seq.Push(context.Background(), testIntent("r1", "repo", "main", "a", 0)); err != nil {
		t.Fatal(err)
	}
	_ = seq.Close()

	// Recover with the same fence: the version index is reloaded, so an old
	// base for the same path conflicts.
	seq2 := newTestSequencer(t, wal, nil)
	if head, _ := seq2.Head("repo", "main"); head != 1 {
		t.Fatalf("recovered head = %d, want 1", head)
	}
	if _, err := seq2.Push(context.Background(), testIntent("r2", "repo", "main", "a", 0)); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict after recovery, got %v", err)
	}
	if _, err := seq2.Push(context.Background(), testIntent("r3", "repo", "main", "b", 1)); err != nil {
		t.Fatal(err)
	}
	_ = seq2.Close()

	// A lower fencing token must be rejected.
	seq3 := newTestSequencer(t, wal, func(c *Config) { c.Lease = fixedLease(0) })
	if _, err := seq3.Push(context.Background(), testIntent("r4", "repo", "main", "c", 2)); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("expected ErrNotLeader with stale fence, got %v", err)
	}
}

func TestSequencerFencingRejectsStaleLease(t *testing.T) {
	wal := newMemWAL()
	wal.heads[repoKey{repo: "repo", branch: "main"}] = Head{RepoID: "repo", Branch: "main", Generation: 5, Fence: 10}
	seq := newTestSequencer(t, wal, func(c *Config) {
		c.Lease = NopLease{Token: 3}
		c.MaxTrackedPaths = 16
	})
	_, err := seq.Push(context.Background(), testIntent("r1", "repo", "main", "a", 5))
	if !errors.Is(err, ErrNotLeader) {
		t.Fatalf("expected ErrNotLeader, got %v", err)
	}
}

func TestSequencerCloseDrainsAndRejects(t *testing.T) {
	wal := newMemWAL()
	wal.delay = 2 * time.Millisecond
	seq := newTestSequencer(t, wal, nil)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _ = seq.Push(ctx, testIntent(fmt.Sprintf("r%d", i), "repo", "main", fmt.Sprintf("p%d", i), 0))
		}(i)
	}
	time.Sleep(time.Millisecond)
	done := make(chan struct{})
	go func() {
		_ = seq.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not drain")
	}
	wg.Wait()
	if _, err := seq.Push(context.Background(), testIntent("late", "repo", "main", "late", 0)); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed after close, got %v", err)
	}
}

func TestIntentSignatureBindsAllFields(t *testing.T) {
	signer, err := pqcrypto.GenerateSigner("ci")
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := signer.PublicKey()
	verifier := pqcrypto.NewVerifier(pub)

	intent := testIntent("r1", "repo", "main", "a", 0)
	if err := intent.Sign(signer); err != nil {
		t.Fatal(err)
	}
	if err := verifier.Verify(SigningDomain, intent.SigningDigest(), intent.Signature); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}

	tamper := func(mutate func(*PushIntent)) {
		copied := *intent
		copied.Deltas = append([]PathDelta(nil), intent.Deltas...)
		mutate(&copied)
		if err := verifier.Verify(SigningDomain, copied.SigningDigest(), copied.Signature); err == nil {
			t.Fatal("tampered intent verified")
		}
	}
	tamper(func(i *PushIntent) { i.Author = "mallory" })
	tamper(func(i *PushIntent) { i.BaseGeneration = 9 })
	tamper(func(i *PushIntent) { i.Deltas[0].Mode = 0o777 })
	tamper(func(i *PushIntent) { i.Deltas[0].Size = 42 })
	tamper(func(i *PushIntent) { i.Deltas[0].BlobDigest = "other" })
	tamper(func(i *PushIntent) { i.MetadataHash = []byte("different") })
}

func TestIntentValidationRejectsBadPaths(t *testing.T) {
	cases := []string{"", "/abs", "a//b", "a/../b", "a/./b", "a\x00b"}
	for _, path := range cases {
		intent := testIntent("r", "repo", "main", path, 0)
		if err := intent.Validate(); err == nil {
			t.Fatalf("path %q validated", path)
		}
	}
}

func TestSequencerGlobalMemoryBudget(t *testing.T) {
	wal := newMemWAL()
	seq := newTestSequencer(t, wal, func(c *Config) {
		c.MaxTrackedPaths = 100
		c.MaxTrackedPathsTotal = 16
	})
	for i := 0; i < 200; i++ {
		if _, err := seq.Push(context.Background(), testIntent(fmt.Sprintf("m%d", i), "repo", "main", fmt.Sprintf("p%d", i), uint64(i))); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	seq.states.maybeCompact()
	if got := seq.states.entries.Load(); got > 16 {
		t.Fatalf("tracked versions %d exceeds budget 16", got)
	}
	if _, err := seq.Push(context.Background(), testIntent("old", "repo", "main", "new", 0)); !errors.Is(err, ErrBaseTooOld) {
		t.Fatalf("expected ErrBaseTooOld after compaction, got %v", err)
	}
}
