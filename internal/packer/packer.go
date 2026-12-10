// Package packer coalesces durable commit records into per-shard namespace
// batches and advances materialized generations.
//
// Correctness model
//
//   - Deltas are applied by generation, not by channel arrival order. Within a
//     batch the highest generation for a path wins.
//   - A batch is flushed only over a contiguous generation run starting at
//     applied+1. A missing generation holds later generations until it arrives.
//   - materialized_generation advances only after every shard in the batch
//     acknowledges. Apply errors never advance it.
//   - Enqueue is non-blocking. On overflow the packer reports a dirty repo so a
//     subscriber can replay from its stored generation offset; it never stalls
//     the sequencer.
//   - Each shard has its own bounded queue and worker, so one slow node cannot
//     block other repositories or shards.
package packer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/radryc/monofs/internal/sequencer"
)

var (
	// ErrClosed is returned by Close-adjacent operations.
	ErrClosed = errors.New("packer: closed")
	// ErrQueueFull indicates a non-blocking enqueue was dropped.
	ErrQueueFull = errors.New("packer: queue full")
)

// ShardLocator maps a path to its owning server node.
type ShardLocator interface {
	NodeForPath(repoID, branch, canonicalPath string) string
}

// ShardApplier applies a coalesced batch to one node.
type ShardApplier interface {
	BatchApply(ctx context.Context, nodeID, repoID, branch string, fromGen, toGen uint64, deltas []sequencer.PathDelta) error
}

// Config configures a Packer.
type Config struct {
	// FlushInterval is the coalescing window. 50-100ms is the design target.
	FlushInterval time.Duration
	// MaxBatchSize caps commits coalesced per repo per flush.
	MaxBatchSize int
	// QueueSize is the inbound commit queue length.
	QueueSize int
	// WorkerQueueSize is the per-shard work queue length.
	WorkerQueueSize int
	// MaxRetries is the number of apply attempts per shard job. Negative
	// means retry until shutdown. Zero selects the default (5).
	MaxRetries int
	// RetryBackoff is the initial backoff between apply attempts.
	RetryBackoff time.Duration
	// ApplyTimeout bounds one BatchApply call.
	ApplyTimeout time.Duration
	// DrainTimeout bounds Close's attempt to flush outstanding work.
	DrainTimeout time.Duration

	Locator ShardLocator
	Applier ShardApplier

	// OnMaterialize is called after every shard in [from,gen] acknowledged.
	OnMaterialize func(repoID, branch string, generation uint64, paths []string)
	// OnDirty is called when enqueue overflows or a batch is abandoned. The
	// consumer must replay from its last materialized generation.
	OnDirty func(repoID, branch, reason string)
	// OnApplyError is called for each failed apply attempt.
	OnApplyError func(repoID, branch, nodeID string, generation uint64, err error)
}

func (c *Config) applyDefaults() {
	if c.FlushInterval <= 0 {
		c.FlushInterval = 100 * time.Millisecond
	}
	if c.MaxBatchSize <= 0 {
		c.MaxBatchSize = 1024
	}
	if c.QueueSize <= 0 {
		c.QueueSize = 8192
	}
	if c.WorkerQueueSize <= 0 {
		c.WorkerQueueSize = 256
	}
	if c.MaxRetries == 0 {
		c.MaxRetries = 5
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = 50 * time.Millisecond
	}
	if c.ApplyTimeout <= 0 {
		c.ApplyTimeout = 30 * time.Second
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = 30 * time.Second
	}
}

type repoKey struct {
	repo   string
	branch string
}

type repoState struct {
	applied      uint64
	pending      map[uint64]*sequencer.CommitRecord
	blockedUntil time.Time
}

type batchState struct {
	id        uint64
	key       repoKey
	fromGen   uint64
	toGen     uint64
	records   []*sequencer.CommitRecord
	paths     []string
	remaining int
	failed    bool
	lastErr   error
}

type shardJob struct {
	batch  *batchState
	nodeID string
	deltas []sequencer.PathDelta
}

type shardResult struct {
	batchID uint64
	key     repoKey
	nodeID  string
	ok      bool
	err     error
}

// Packer coalesces and applies commits.
type Packer struct {
	cfg Config

	inCh     chan *sequencer.CommitRecord
	resultCh chan shardResult
	stopCh   chan struct{}
	doneCh   chan struct{}

	sendMu   sync.Mutex
	inflight atomic.Int64
	closed   atomic.Bool
	wg       sync.WaitGroup

	mu      sync.Mutex
	repos   map[repoKey]*repoState
	batches map[repoKey]*batchState
	backlog []*shardJob
	nextID  uint64

	workersMu sync.Mutex
	workers   map[string]*shardWorker

	dropped atomic.Uint64
}

// New creates a Packer and starts its run loop.
func New(cfg Config) (*Packer, error) {
	cfg.applyDefaults()
	if cfg.Locator == nil {
		return nil, fmt.Errorf("packer: Locator is required")
	}
	if cfg.Applier == nil {
		return nil, fmt.Errorf("packer: Applier is required")
	}
	p := &Packer{
		cfg:      cfg,
		inCh:     make(chan *sequencer.CommitRecord, cfg.QueueSize),
		resultCh: make(chan shardResult, 1024),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
		repos:    make(map[repoKey]*repoState),
		batches:  make(map[repoKey]*batchState),
		workers:  make(map[string]*shardWorker),
	}
	p.wg.Add(1)
	go p.run()
	return p, nil
}

// Enqueue submits a durable commit. It never blocks: false means the commit
// was dropped and OnDirty was signalled.
func (p *Packer) Enqueue(rec *sequencer.CommitRecord) bool {
	if p == nil || rec == nil {
		return false
	}
	p.sendMu.Lock()
	if p.closed.Load() {
		p.sendMu.Unlock()
		return false
	}
	p.inflight.Add(1)
	p.sendMu.Unlock()

	select {
	case p.inCh <- rec:
		p.inflight.Add(-1)
		packerEnqueued.Inc()
		packerQueueDepth.Set(float64(len(p.inCh)))
		return true
	default:
		p.inflight.Add(-1)
		p.dropped.Add(1)
		packerDropped.Inc()
		p.notifyDirty(rec.RepoID, rec.Branch, "queue full")
		return false
	}
}

// MaterializedGeneration returns the highest contiguous materialized generation.
func (p *Packer) MaterializedGeneration(repoID, branch string) (uint64, bool) {
	if p == nil {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.repos[repoKey{repo: repoID, branch: branch}]
	if st == nil {
		return 0, false
	}
	return st.applied, true
}

// Close drains accepted commits, waits for outstanding applies (bounded by
// DrainTimeout), then stops the workers.
func (p *Packer) Close() error {
	if p == nil {
		return nil
	}
	p.sendMu.Lock()
	if p.closed.Swap(true) {
		p.sendMu.Unlock()
		return nil
	}
	close(p.stopCh)
	p.sendMu.Unlock()
	p.wg.Wait()
	return nil
}

func (p *Packer) run() {
	defer p.wg.Done()
	defer close(p.doneCh)

	ticker := time.NewTicker(p.cfg.FlushInterval)
	defer ticker.Stop()
	backlogTicker := time.NewTicker(10 * time.Millisecond)
	defer backlogTicker.Stop()

	for {
		select {
		case rec := <-p.inCh:
			p.accept(rec)
		case res := <-p.resultCh:
			p.handleResult(res)
		case <-ticker.C:
			p.flush()
		case <-backlogTicker.C:
			p.dispatchBacklog()
		case <-p.stopCh:
			p.shutdown()
			return
		}
	}
}

func (p *Packer) shutdown() {
	// Drain accepted commits. Senders are non-blocking, so inflight only needs
	// a short drain window.
	deadline := time.Now().Add(p.cfg.DrainTimeout)
	for {
		drained := false
		for {
			select {
			case rec := <-p.inCh:
				p.accept(rec)
				drained = true
			default:
				goto check
			}
		}
	check:
		if !drained && p.inflight.Load() == 0 {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Flush everything that is contiguous, then dispatch the backlog. Results
	// are drained here because the main select is no longer running.
	for {
		p.drainResults()
		p.flush()
		p.dispatchBacklog()
		p.drainResults()
		p.mu.Lock()
		outstanding := len(p.batches)
		p.mu.Unlock()
		if outstanding == 0 {
			break
		}
		if time.Now().After(deadline) {
			p.markOutstandingDirty()
			break
		}
		time.Sleep(time.Millisecond)
	}
	p.stopWorkers()
}

func (p *Packer) drainResults() {
	for {
		select {
		case res := <-p.resultCh:
			p.handleResult(res)
		default:
			return
		}
	}
}

func (p *Packer) markOutstandingDirty() {
	p.mu.Lock()
	keys := make([]repoKey, 0, len(p.batches))
	for key := range p.batches {
		keys = append(keys, key)
	}
	pending := make([]repoKey, 0)
	for key, st := range p.repos {
		if len(st.pending) > 0 {
			pending = append(pending, key)
		}
	}
	p.mu.Unlock()

	// Callbacks must run outside p.mu: OnDirty may query materialized state.
	for _, key := range keys {
		p.notifyDirty(key.repo, key.branch, "shutdown drain timeout")
	}
	for _, key := range pending {
		p.notifyDirty(key.repo, key.branch, "shutdown with pending generations")
	}
}

func (p *Packer) accept(rec *sequencer.CommitRecord) {
	if rec == nil || rec.Generation == 0 {
		return
	}
	key := repoKey{repo: rec.RepoID, branch: rec.Branch}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.repos[key]
	if st == nil {
		st = &repoState{pending: make(map[uint64]*sequencer.CommitRecord)}
		p.repos[key] = st
	}
	if rec.Generation <= st.applied {
		return
	}
	if _, ok := st.pending[rec.Generation]; ok {
		return
	}
	st.pending[rec.Generation] = rec
}

func (p *Packer) flush() {
	now := time.Now()
	type prepared struct {
		key     repoKey
		records []*sequencer.CommitRecord
	}
	var ready []prepared

	p.mu.Lock()
	for key, st := range p.repos {
		if p.batches[key] != nil || now.Before(st.blockedUntil) {
			continue
		}
		gens := make([]uint64, 0, len(st.pending))
		for gen := range st.pending {
			gens = append(gens, gen)
		}
		sort.Slice(gens, func(i, j int) bool { return gens[i] < gens[j] })
		expected := st.applied + 1
		records := make([]*sequencer.CommitRecord, 0, p.cfg.MaxBatchSize)
		for _, gen := range gens {
			if gen != expected || len(records) >= p.cfg.MaxBatchSize {
				break
			}
			records = append(records, st.pending[gen])
			expected++
		}
		if len(records) == 0 {
			continue
		}
		for _, rec := range records {
			delete(st.pending, rec.Generation)
		}
		ready = append(ready, prepared{key: key, records: records})
	}
	p.mu.Unlock()

	for _, item := range ready {
		p.prepareBatch(item.key, item.records)
	}
}

func (p *Packer) prepareBatch(key repoKey, records []*sequencer.CommitRecord) {
	type pathVersion struct {
		delta sequencer.PathDelta
		gen   uint64
	}
	byPath := make(map[string]pathVersion, len(records)*2)
	for _, rec := range records {
		for _, delta := range rec.Deltas {
			prev, ok := byPath[delta.CanonicalPath]
			if !ok || rec.Generation >= prev.gen {
				byPath[delta.CanonicalPath] = pathVersion{delta: delta, gen: rec.Generation}
			}
		}
	}

	byNode := make(map[string][]sequencer.PathDelta)
	paths := make([]string, 0, len(byPath))
	for path, pv := range byPath {
		paths = append(paths, path)
		nodeID := p.cfg.Locator.NodeForPath(key.repo, key.branch, path)
		byNode[nodeID] = append(byNode[nodeID], pv.delta)
	}
	sort.Strings(paths)

	toGen := records[len(records)-1].Generation
	batch := &batchState{
		id:        0,
		key:       key,
		fromGen:   records[0].Generation,
		toGen:     toGen,
		records:   records,
		paths:     paths,
		remaining: len(byNode),
	}

	p.mu.Lock()
	p.nextID++
	batch.id = p.nextID
	p.batches[key] = batch
	p.mu.Unlock()

	if len(byNode) == 0 {
		p.finishBatch(batch)
		return
	}
	for nodeID, deltas := range byNode {
		job := &shardJob{batch: batch, nodeID: nodeID, deltas: deltas}
		if !p.dispatch(job) {
			p.mu.Lock()
			p.backlog = append(p.backlog, job)
			p.mu.Unlock()
		}
	}
}

func (p *Packer) handleResult(res shardResult) {
	p.mu.Lock()
	batch := p.batches[res.key]
	if batch == nil || batch.id != res.batchID {
		p.mu.Unlock()
		return
	}
	if !res.ok {
		batch.failed = true
		batch.lastErr = res.err
	}
	batch.remaining--
	done := batch.remaining <= 0
	p.mu.Unlock()

	if !done {
		return
	}
	if batch.failed {
		p.retryBatch(batch)
		return
	}
	p.finishBatch(batch)
}

func (p *Packer) retryBatch(batch *batchState) {
	p.mu.Lock()
	delete(p.batches, batch.key)
	st := p.repos[batch.key]
	if st == nil {
		st = &repoState{pending: make(map[uint64]*sequencer.CommitRecord)}
		p.repos[batch.key] = st
	}
	for _, rec := range batch.records {
		if rec.Generation > st.applied {
			st.pending[rec.Generation] = rec
		}
	}
	st.blockedUntil = time.Now().Add(p.cfg.RetryBackoff)
	p.mu.Unlock()
	packerApplyFailures.Inc()
	if p.cfg.OnDirty != nil {
		p.cfg.OnDirty(batch.key.repo, batch.key.branch, "apply failed; batch requeued")
	}
}

func (p *Packer) finishBatch(batch *batchState) {
	p.mu.Lock()
	delete(p.batches, batch.key)
	st := p.repos[batch.key]
	if st == nil {
		st = &repoState{pending: make(map[uint64]*sequencer.CommitRecord)}
		p.repos[batch.key] = st
	}
	if batch.toGen > st.applied {
		st.applied = batch.toGen
	}
	applied := st.applied
	p.mu.Unlock()

	packerBatchesApplied.Inc()
	packerMaterializedGen.WithLabelValues(batch.key.repo, batch.key.branch).Set(float64(applied))
	if p.cfg.OnMaterialize != nil {
		func() {
			defer func() { _ = recover() }()
			p.cfg.OnMaterialize(batch.key.repo, batch.key.branch, applied, batch.paths)
		}()
	}
}

func (p *Packer) dispatch(job *shardJob) bool {
	w := p.workerFor(job.nodeID)
	select {
	case w.ch <- job:
		packerWorkerQueueDepth.WithLabelValues(job.nodeID).Set(float64(len(w.ch)))
		return true
	default:
		return false
	}
}

func (p *Packer) dispatchBacklog() {
	p.mu.Lock()
	backlog := p.backlog
	p.backlog = nil
	p.mu.Unlock()
	if len(backlog) == 0 {
		return
	}
	var remaining []*shardJob
	for _, job := range backlog {
		if !p.dispatch(job) {
			remaining = append(remaining, job)
		}
	}
	if len(remaining) > 0 {
		p.mu.Lock()
		p.backlog = append(remaining, p.backlog...)
		p.mu.Unlock()
	}
}

func (p *Packer) workerFor(nodeID string) *shardWorker {
	p.workersMu.Lock()
	defer p.workersMu.Unlock()
	w := p.workers[nodeID]
	if w == nil {
		w = &shardWorker{
			nodeID: nodeID,
			ch:     make(chan *shardJob, p.cfg.WorkerQueueSize),
			stop:   make(chan struct{}),
			done:   make(chan struct{}),
			p:      p,
		}
		p.workers[nodeID] = w
		go w.loop()
	}
	return w
}

func (p *Packer) stopWorkers() {
	p.workersMu.Lock()
	workers := make([]*shardWorker, 0, len(p.workers))
	for _, w := range p.workers {
		close(w.stop)
		workers = append(workers, w)
	}
	p.workersMu.Unlock()
	for _, w := range workers {
		<-w.done
	}
}

func (p *Packer) notifyDirty(repoID, branch, reason string) {
	if p.cfg.OnDirty == nil {
		return
	}
	func() {
		defer func() { _ = recover() }()
		p.cfg.OnDirty(repoID, branch, reason)
	}()
}

func (p *Packer) reportApplyError(repoID, branch, nodeID string, gen uint64, err error) {
	if p.cfg.OnApplyError == nil {
		return
	}
	func() {
		defer func() { _ = recover() }()
		p.cfg.OnApplyError(repoID, branch, nodeID, gen, err)
	}()
}
