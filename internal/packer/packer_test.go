package packer

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/sequencer"
)

type fakeLocator struct {
	mu    sync.Mutex
	nodes map[string]string // path -> node (or "*" default)
}

func (l *fakeLocator) NodeForPath(_, _, path string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if node, ok := l.nodes[path]; ok {
		return node
	}
	if node, ok := l.nodes["*"]; ok {
		return node
	}
	return "node-1"
}

type applyCall struct {
	node   string
	from   uint64
	to     uint64
	deltas []sequencer.PathDelta
}

type fakeApplier struct {
	mu       sync.Mutex
	calls    []applyCall
	failures map[string]int
	delay    map[string]time.Duration
}

func newFakeApplier() *fakeApplier {
	return &fakeApplier{failures: make(map[string]int), delay: make(map[string]time.Duration)}
}

func (a *fakeApplier) BatchApply(ctx context.Context, nodeID, _, _ string, from, to uint64, deltas []sequencer.PathDelta) error {
	if d := a.delay[nodeID]; d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failures[nodeID] > 0 {
		a.failures[nodeID]--
		return fmt.Errorf("injected apply failure on %s", nodeID)
	}
	a.calls = append(a.calls, applyCall{node: nodeID, from: from, to: to, deltas: append([]sequencer.PathDelta(nil), deltas...)})
	return nil
}

func (a *fakeApplier) snapshot() []applyCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]applyCall(nil), a.calls...)
}

func (a *fakeApplier) setFailures(node string, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failures[node] = n
}

func (a *fakeApplier) setDelay(node string, d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.delay[node] = d
}

func testRecord(repo, branch string, gen uint64, path, digest string) *sequencer.CommitRecord {
	return &sequencer.CommitRecord{
		RepoID: repo, Branch: branch, Generation: gen,
		Deltas: []sequencer.PathDelta{{
			CanonicalPath: path, Op: sequencer.DeltaModify, BlobDigest: digest, Mode: 0o644,
		}},
	}
}

func waitMaterialized(t *testing.T, p *Packer, repo, branch string, want uint64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got, ok := p.MaterializedGeneration(repo, branch); ok && got >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	got, _ := p.MaterializedGeneration(repo, branch)
	t.Fatalf("materialized generation = %d, want %d", got, want)
}

func newTestPacker(t *testing.T, applier *fakeApplier, locator ShardLocator, mutate func(*Config)) *Packer {
	t.Helper()
	cfg := Config{
		FlushInterval: 5 * time.Millisecond,
		RetryBackoff:  5 * time.Millisecond,
		Locator:       locator,
		Applier:       applier,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestPackerCoalescesHighestGeneration(t *testing.T) {
	applier := newFakeApplier()
	locator := &fakeLocator{nodes: map[string]string{"*": "node-1"}}
	p := newTestPacker(t, applier, locator, nil)

	p.Enqueue(testRecord("repo", "main", 1, "hot", "g1"))
	p.Enqueue(testRecord("repo", "main", 2, "hot", "g2"))
	p.Enqueue(testRecord("repo", "main", 3, "hot", "g3"))
	waitMaterialized(t, p, "repo", "main", 3)

	calls := applier.snapshot()
	if len(calls) != 1 {
		t.Fatalf("expected 1 coalesced call, got %d", len(calls))
	}
	if len(calls[0].deltas) != 1 || calls[0].deltas[0].BlobDigest != "g3" {
		t.Fatalf("expected highest generation delta, got %+v", calls[0].deltas)
	}
	if calls[0].from != 1 || calls[0].to != 3 {
		t.Fatalf("range = %d..%d, want 1..3", calls[0].from, calls[0].to)
	}
}

func TestPackerOutOfOrderAppliesByGeneration(t *testing.T) {
	applier := newFakeApplier()
	locator := &fakeLocator{nodes: map[string]string{"*": "node-1"}}
	p := newTestPacker(t, applier, locator, nil)

	p.Enqueue(testRecord("repo", "main", 2, "a", "g2"))
	p.Enqueue(testRecord("repo", "main", 1, "a", "g1"))
	waitMaterialized(t, p, "repo", "main", 2)

	calls := applier.snapshot()
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	if calls[0].deltas[0].BlobDigest != "g2" {
		t.Fatalf("arrival order won over generation: %+v", calls[0].deltas)
	}
}

func TestPackerGapHoldsMaterialization(t *testing.T) {
	applier := newFakeApplier()
	locator := &fakeLocator{nodes: map[string]string{"*": "node-1"}}
	p := newTestPacker(t, applier, locator, nil)

	p.Enqueue(testRecord("repo", "main", 1, "a", "g1"))
	p.Enqueue(testRecord("repo", "main", 3, "c", "g3"))
	waitMaterialized(t, p, "repo", "main", 1)
	time.Sleep(30 * time.Millisecond)
	if got, _ := p.MaterializedGeneration("repo", "main"); got != 1 {
		t.Fatalf("materialized %d while generation 2 is missing", got)
	}

	p.Enqueue(testRecord("repo", "main", 2, "b", "g2"))
	waitMaterialized(t, p, "repo", "main", 3)
}

func TestPackerApplyFailureDoesNotAdvance(t *testing.T) {
	applier := newFakeApplier()
	applier.setFailures("node-1", 1)
	locator := &fakeLocator{nodes: map[string]string{"*": "node-1"}}
	p := newTestPacker(t, applier, locator, func(c *Config) {
		c.MaxRetries = 1
		c.RetryBackoff = 300 * time.Millisecond
	})

	p.Enqueue(testRecord("repo", "main", 1, "a", "g1"))
	time.Sleep(20 * time.Millisecond)
	if got, _ := p.MaterializedGeneration("repo", "main"); got != 0 {
		t.Fatalf("materialized advanced on apply failure: %d", got)
	}
	waitMaterialized(t, p, "repo", "main", 1)
}

func TestPackerPerRepoMaterialization(t *testing.T) {
	applier := newFakeApplier()
	locator := &fakeLocator{nodes: map[string]string{"*": "node-1"}}
	p := newTestPacker(t, applier, locator, nil)

	p.Enqueue(testRecord("repo-a", "main", 1, "a", "a1"))
	p.Enqueue(testRecord("repo-b", "main", 1, "b", "b1"))
	waitMaterialized(t, p, "repo-a", "main", 1)
	waitMaterialized(t, p, "repo-b", "main", 1)
	if got, _ := p.MaterializedGeneration("repo-a", "main"); got != 1 {
		t.Fatalf("repo-a = %d", got)
	}
	if got, _ := p.MaterializedGeneration("repo-b", "main"); got != 1 {
		t.Fatalf("repo-b = %d", got)
	}
}

func TestPackerSlowShardDoesNotBlockOtherRepos(t *testing.T) {
	applier := newFakeApplier()
	applier.setDelay("slow", 150*time.Millisecond)
	locator := &fakeLocator{nodes: map[string]string{
		"slow": "slow",
		"fast": "fast",
		"*":    "fast",
	}}
	p := newTestPacker(t, applier, locator, nil)

	p.Enqueue(testRecord("repo-slow", "main", 1, "slow", "s1"))
	p.Enqueue(testRecord("repo-fast", "main", 1, "fast", "f1"))
	waitMaterialized(t, p, "repo-fast", "main", 1)
	if got, _ := p.MaterializedGeneration("repo-slow", "main"); got >= 1 {
		t.Fatalf("slow repo materialized before slow shard finished: %d", got)
	}
	waitMaterialized(t, p, "repo-slow", "main", 1)
}

func TestPackerCloseDrains(t *testing.T) {
	applier := newFakeApplier()
	locator := &fakeLocator{nodes: map[string]string{"*": "node-1"}}
	p, err := New(Config{
		FlushInterval: 50 * time.Millisecond,
		Locator:       locator,
		Applier:       applier,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Enqueue(testRecord("repo", "main", 1, "a", "g1"))
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if len(applier.snapshot()) == 0 {
		t.Fatal("Close did not flush the accepted commit")
	}
}

func TestPackerEnqueueAfterClose(t *testing.T) {
	applier := newFakeApplier()
	locator := &fakeLocator{nodes: map[string]string{"*": "node-1"}}
	p, err := New(Config{Locator: locator, Applier: applier})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Close()
	if p.Enqueue(testRecord("repo", "main", 1, "a", "g1")) {
		t.Fatal("enqueue succeeded after close")
	}
}
