package sequencer

import (
	"context"
	"fmt"
	"time"

	"github.com/radryc/monofs/internal/pqcrypto"
)

// Head is a durable per-(repo, branch) head recovered at startup.
type Head struct {
	RepoID     string
	Branch     string
	Generation uint64
	Fence      uint64
}

// CommitRecord is the durable unit written by the WAL. It contains everything
// needed to verify the commit and rebuild history; the signature is stored in
// the same record/batch so a crash cannot leave an unsigned commit.
type CommitRecord struct {
	RequestID      string                    `json:"request_id,omitempty"`
	RepoID         string                    `json:"repo_id"`
	Branch         string                    `json:"branch"`
	Generation     uint64                    `json:"generation"`
	Fence          uint64                    `json:"fence,omitempty"`
	BaseGeneration uint64                    `json:"base_generation"`
	Author         string                    `json:"author,omitempty"`
	PrincipalID    string                    `json:"principal_id,omitempty"`
	TimestampNS    int64                     `json:"timestamp_unix_ns"`
	MetadataHash   []byte                    `json:"metadata_hash,omitempty"`
	Deltas         []PathDelta               `json:"deltas"`
	Signature      *pqcrypto.HybridSignature `json:"signature,omitempty"`
}

// WALStore persists ordered commit batches durably. AppendBatch must fsync
// before returning nil; callers rely on that for the durability claim.
type WALStore interface {
	AppendBatch(ctx context.Context, records []*CommitRecord) error
	Recover(ctx context.Context) ([]Head, error)
}

// VersionLoader optionally reconstructs the recent version index at startup.
// When it is not implemented, recovery sets minTracked to the recovered head,
// which is safe but forces clients with older bases to rebase once.
type VersionLoader interface {
	LoadVersions(ctx context.Context, repoID, branch string, fromGen, toGen uint64) (map[string]uint64, error)
}

// CommitEvent is delivered after a commit is durable and published. It must be
// handled quickly; the sequencer calls it from its commit worker.
type CommitEvent struct {
	RepoID      string
	Branch      string
	Generation  uint64
	Fence       uint64
	RequestID   string
	TimestampNS int64
	Deltas      []PathDelta
}

// CommitCallback receives durable commit events.
type CommitCallback func(CommitEvent)

// Lease provides a monotonic fencing token for single-writer deployments.
// Fence must return the current token, and return an error when this process
// no longer holds the lease.
type Lease interface {
	Fence(ctx context.Context) (uint64, error)
}

// NopLease is a single-writer lease for deployments with one sequencer. It is
// also used by tests.
type NopLease struct {
	Token uint64
}

// Fence implements Lease.
func (l NopLease) Fence(context.Context) (uint64, error) {
	if l.Token == 0 {
		return 1, nil
	}
	return l.Token, nil
}

// ErrWALFence is wrapped when a WAL append is attempted with a stale fence.
var ErrWALFence = fmt.Errorf("%w: fencing token rejected", ErrNotLeader)

// walBatch is the worker's internal batch.
type walBatch struct {
	works  []*walWork
	bytes  int
	oldest time.Time
}

// walWork is one intent waiting for generation assignment and durability.
type walWork struct {
	intent   *PushIntent
	res      uint64
	enqueue  time.Time
	done     chan workResult
	dedupKey string
}

type workResult struct {
	generation uint64
	fence      uint64
	err        error
}

func (b *walBatch) reset() {
	b.works = b.works[:0]
	b.bytes = 0
	b.oldest = time.Time{}
}
