// Package commitstore implements the durable WAL for the commit sequencer.
//
// Layout (all keys are inside a Pebble-backed metastore):
//
//	heads/<repo>\x00<branch>                  -> JSON {generation, fence}
//	commit/<repo>\x00<branch>\x00<BE64 gen>   -> JSON CommitRecord (no signature)
//	sig/<repo>\x00<branch>\x00<BE64 gen>      -> JSON HybridSignature
//
// commit/ and sig/ are written in the same atomic Pebble batch, so a crash
// cannot leave an unsigned commit. Signatures are stored out of line so log
// and blame scans over commit/ do not read 3.3 KB per record.
package commitstore

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/radryc/monofs/internal/metastore"
	"github.com/radryc/monofs/internal/pqcrypto"
	"github.com/radryc/monofs/internal/sequencer"
)

const (
	bucketHeads  = "pq_heads"
	bucketCommit = "pq_commit"
	bucketSig    = "pq_sig"
)

// Store is a durable sequencer WAL.
type Store struct {
	meta *metastore.Store
}

// Options configures the store.
type Options struct {
	// CacheSize and MemTableSize are passed to the metastore.
	CacheSize    int64
	MemTableSize uint64
}

// Open opens or creates the commit store at dir.
func Open(dir string, opts Options) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("commitstore: directory is required")
	}
	meta, err := metastore.Open(dir, metastore.Options{
		Sync:         true,
		CacheSize:    opts.CacheSize,
		MemTableSize: opts.MemTableSize,
	})
	if err != nil {
		return nil, fmt.Errorf("commitstore: open: %w", err)
	}
	return &Store{meta: meta}, nil
}

// Close closes the underlying store.
func (s *Store) Close() error {
	if s == nil || s.meta == nil {
		return nil
	}
	return s.meta.Close()
}

// AppendBatch writes heads, commits and signatures atomically and fsyncs.
func (s *Store) AppendBatch(ctx context.Context, records []*sequencer.CommitRecord) error {
	if len(records) == 0 {
		return nil
	}
	return s.meta.Update(func(tx metastore.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, rec := range records {
			if rec == nil {
				return fmt.Errorf("commitstore: nil record")
			}
			if rec.RepoID == "" || rec.Branch == "" {
				return fmt.Errorf("commitstore: repo and branch are required")
			}
			if rec.Generation == 0 {
				return fmt.Errorf("commitstore: generation must be > 0")
			}
			head, err := readHead(tx, rec.RepoID, rec.Branch)
			if err != nil {
				return err
			}
			if rec.Generation != head.Generation+1 {
				return fmt.Errorf("commitstore: %s/%s generation %d after %d", rec.RepoID, rec.Branch, rec.Generation, head.Generation)
			}

			sig := rec.Signature
			commit := *rec
			commit.Signature = nil
			commitValue, err := json.Marshal(&commit)
			if err != nil {
				return fmt.Errorf("commitstore: marshal commit: %w", err)
			}
			if err := tx.Put(bucketCommit, commitKey(rec.RepoID, rec.Branch, rec.Generation), commitValue, 0); err != nil {
				return err
			}
			if sig != nil {
				sigValue, err := json.Marshal(sig)
				if err != nil {
					return fmt.Errorf("commitstore: marshal signature: %w", err)
				}
				if err := tx.Put(bucketSig, commitKey(rec.RepoID, rec.Branch, rec.Generation), sigValue, 0); err != nil {
					return err
				}
			}
			head.Generation = rec.Generation
			head.Fence = rec.Fence
			headValue, err := json.Marshal(head)
			if err != nil {
				return fmt.Errorf("commitstore: marshal head: %w", err)
			}
			if err := tx.Put(bucketHeads, headKey(rec.RepoID, rec.Branch), headValue, 0); err != nil {
				return err
			}
		}
		return nil
	})
}

// Recover returns every durable head.
func (s *Store) Recover(ctx context.Context) ([]sequencer.Head, error) {
	var heads []sequencer.Head
	err := s.meta.View(func(tx metastore.Tx) error {
		return tx.ScanPrefix(bucketHeads, nil, func(_, value []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rec headRecord
			if err := json.Unmarshal(value, &rec); err != nil {
				return fmt.Errorf("commitstore: decode head: %w", err)
			}
			heads = append(heads, sequencer.Head{
				RepoID:     rec.RepoID,
				Branch:     rec.Branch,
				Generation: rec.Generation,
				Fence:      rec.Fence,
			})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return heads, nil
}

// LoadVersions rebuilds the path -> highest generation index for the given
// generation range. It scans commit/ only (signatures are out of line).
func (s *Store) LoadVersions(ctx context.Context, repoID, branch string, fromGen, toGen uint64) (map[string]uint64, error) {
	versions := make(map[string]uint64, 1024)
	if fromGen == 0 {
		fromGen = 1
	}
	if toGen < fromGen {
		return versions, nil
	}
	lower := commitKey(repoID, branch, fromGen)
	upper := commitKey(repoID, branch, toGen)
	// Inclusive upper bound: append a 0xff byte so the prefix range includes
	// the record at toGen.
	upper = append(upper, 0xff)
	err := s.meta.View(func(tx metastore.Tx) error {
		return tx.ScanRange(bucketCommit, lower, upper, func(_, value []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rec sequencer.CommitRecord
			if err := json.Unmarshal(value, &rec); err != nil {
				return fmt.Errorf("commitstore: decode commit: %w", err)
			}
			for _, delta := range rec.Deltas {
				versions[delta.CanonicalPath] = rec.Generation
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return versions, nil
}

// LoadRecord returns a commit with its signature attached.
func (s *Store) LoadRecord(ctx context.Context, repoID, branch string, generation uint64) (*sequencer.CommitRecord, error) {
	var rec sequencer.CommitRecord
	err := s.meta.View(func(tx metastore.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := commitKey(repoID, branch, generation)
		value, err := tx.Get(bucketCommit, key)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(value, &rec); err != nil {
			return fmt.Errorf("commitstore: decode commit: %w", err)
		}
		sigValue, err := tx.Get(bucketSig, key)
		if err == nil {
			var sig pqcrypto.HybridSignature
			if err := json.Unmarshal(sigValue, &sig); err != nil {
				return fmt.Errorf("commitstore: decode signature: %w", err)
			}
			rec.Signature = &sig
		} else if !isNotFound(err) {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

type headRecord struct {
	RepoID     string `json:"repo_id"`
	Branch     string `json:"branch"`
	Generation uint64 `json:"generation"`
	Fence      uint64 `json:"fence"`
}

func readHead(tx metastore.Tx, repoID, branch string) (headRecord, error) {
	head := headRecord{RepoID: repoID, Branch: branch}
	value, err := tx.Get(bucketHeads, headKey(repoID, branch))
	if err != nil {
		if isNotFound(err) {
			return head, nil
		}
		return head, err
	}
	if err := json.Unmarshal(value, &head); err != nil {
		return head, fmt.Errorf("commitstore: decode head: %w", err)
	}
	return head, nil
}

func headKey(repoID, branch string) []byte {
	key := make([]byte, 0, len(repoID)+len(branch)+2)
	key = append(key, repoID...)
	key = append(key, 0)
	key = append(key, branch...)
	return key
}

func commitKey(repoID, branch string, generation uint64) []byte {
	key := make([]byte, 0, len(repoID)+len(branch)+1+1+8)
	key = append(key, repoID...)
	key = append(key, 0)
	key = append(key, branch...)
	key = append(key, 0)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], generation)
	return append(key, buf[:]...)
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	return err == metastore.ErrKeyNotFound || strings.Contains(err.Error(), "key not found")
}

// MaxGeneration is the largest generation representable in a key.
const MaxGeneration = math.MaxUint64
