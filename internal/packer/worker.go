package packer

import (
	"context"
	"time"
)

// shardWorker serializes applies for one node. Each node has its own goroutine
// and bounded queue, so a slow node cannot block other shards.
type shardWorker struct {
	nodeID string
	ch     chan *shardJob
	stop   chan struct{}
	done   chan struct{}
	p      *Packer
}

func (w *shardWorker) loop() {
	defer close(w.done)
	for {
		select {
		case job := <-w.ch:
			w.execute(job)
		case <-w.stop:
			for {
				select {
				case job := <-w.ch:
					w.execute(job)
				default:
					return
				}
			}
		}
	}
}

func (w *shardWorker) execute(job *shardJob) {
	if job == nil || job.batch == nil {
		return
	}
	attempts := 0
	backoff := w.p.cfg.RetryBackoff
	for {
		ctx, cancel := context.WithTimeout(context.Background(), w.p.cfg.ApplyTimeout)
		err := w.p.cfg.Applier.BatchApply(
			ctx,
			job.nodeID,
			job.batch.key.repo,
			job.batch.key.branch,
			job.batch.fromGen,
			job.batch.toGen,
			job.deltas,
		)
		cancel()
		if err == nil {
			w.send(shardResult{
				batchID: job.batch.id,
				key:     job.batch.key,
				nodeID:  job.nodeID,
				ok:      true,
			})
			return
		}
		w.p.reportApplyError(job.batch.key.repo, job.batch.key.branch, job.nodeID, job.batch.toGen, err)
		attempts++
		if w.p.cfg.MaxRetries >= 0 && attempts >= w.p.cfg.MaxRetries {
			w.send(shardResult{
				batchID: job.batch.id,
				key:     job.batch.key,
				nodeID:  job.nodeID,
				ok:      false,
				err:     err,
			})
			return
		}
		select {
		case <-time.After(backoff):
		case <-w.stop:
			w.send(shardResult{
				batchID: job.batch.id,
				key:     job.batch.key,
				nodeID:  job.nodeID,
				ok:      false,
				err:     err,
			})
			return
		}
		if backoff < time.Second {
			backoff *= 2
		}
	}
}

func (w *shardWorker) send(res shardResult) {
	// Prefer delivering the result: during shutdown stopCh is already closed,
	// and a plain select would randomly drop a result that fits in the buffer,
	// leaving the batch outstanding until the drain deadline.
	select {
	case w.p.resultCh <- res:
		return
	default:
	}
	select {
	case w.p.resultCh <- res:
	case <-w.p.stopCh:
	}
}
