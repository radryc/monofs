// Package sequencer implements an in-memory Optimistic Concurrency Control
// (OCC) commit sequencer with group-commit WAL batching.
//
// # Correctness model
//
// A push is accepted only if every path in the intent has not been modified
// after the client's BaseGeneration. Conflict state is kept per (repo, branch)
// in a bounded index. When the index must prune old versions, it raises a
// floor: any later push whose BaseGeneration is below that floor is rejected
// with ErrBaseTooOld instead of being silently accepted. This is the core fix
// for the bounded-ring bug in the original design: pruning may cost a rebase,
// but it never loses a conflict.
//
// Generations are assigned and published only after the WAL acknowledges the
// batch. A failed or timed-out append leaves the committed head unchanged.
// Callers that retry must reuse the same RequestID; duplicate request ids
// return the original result.
package sequencer

import (
	"fmt"
	"sort"
	"strings"

	"github.com/radryc/monofs/internal/pqcrypto"
)

// DeltaOp is the operation applied to a path.
type DeltaOp uint8

const (
	// DeltaAdd creates a path.
	DeltaAdd DeltaOp = 1
	// DeltaModify updates an existing path.
	DeltaModify DeltaOp = 2
	// DeltaDelete removes a path.
	DeltaDelete DeltaOp = 3
)

// String implements fmt.Stringer.
func (o DeltaOp) String() string {
	switch o {
	case DeltaAdd:
		return "add"
	case DeltaModify:
		return "modify"
	case DeltaDelete:
		return "delete"
	default:
		return fmt.Sprintf("op(%d)", uint8(o))
	}
}

// PathDelta is one path mutation in a commit intent.
type PathDelta struct {
	CanonicalPath string
	Op            DeltaOp
	BlobDigest    string
	Mode          uint32
	Size          uint64
}

// PushIntent is a client commit request.
type PushIntent struct {
	RequestID      string
	RepoID         string
	Branch         string
	BaseGeneration uint64
	Author         string
	PrincipalID    string
	TimestampNS    int64
	// MetadataHash is SHA3-256(encrypted commit metadata). It binds the
	// encrypted message/headers into the signature without exposing them.
	MetadataHash []byte
	Deltas       []PathDelta
	Signature    *pqcrypto.HybridSignature
}

// SigningDomain is the domain separator for sequencer intent signatures.
const SigningDomain = "sequencer.push-intent"

// SigningDigest returns the canonical transcript covered by the intent
// signature. Every field that the sequencer persists or acts on is included,
// with length prefixes, so changing mode/size/author/timestamp or swapping the
// encrypted metadata invalidates the signature.
func (i *PushIntent) SigningDigest() []byte {
	t := pqcrypto.NewTranscript(SigningDomain)
	t.WriteString("push-intent")
	t.WriteUint64(uint64(pqcrypto.Version))
	t.WriteString(i.RepoID)
	t.WriteString(i.Branch)
	t.WriteUint64(i.BaseGeneration)
	t.WriteString(i.RequestID)
	t.WriteString(i.Author)
	t.WriteString(i.PrincipalID)
	t.WriteUint64(uint64(i.TimestampNS))
	t.WriteBytes(i.MetadataHash)
	t.WriteUint64(uint64(len(i.Deltas)))

	deltas := make([]PathDelta, len(i.Deltas))
	copy(deltas, i.Deltas)
	sort.Slice(deltas, func(a, b int) bool {
		left, right := deltas[a], deltas[b]
		if left.CanonicalPath != right.CanonicalPath {
			return left.CanonicalPath < right.CanonicalPath
		}
		if left.Op != right.Op {
			return left.Op < right.Op
		}
		if left.BlobDigest != right.BlobDigest {
			return left.BlobDigest < right.BlobDigest
		}
		if left.Mode != right.Mode {
			return left.Mode < right.Mode
		}
		return left.Size < right.Size
	})
	for _, d := range deltas {
		t.WriteString(d.CanonicalPath)
		t.WriteUint64(uint64(d.Op))
		t.WriteString(d.BlobDigest)
		t.WriteUint32(d.Mode)
		t.WriteUint64(d.Size)
	}
	return t.Sum()
}

// Sign signs the intent with a hybrid signer.
func (i *PushIntent) Sign(signer *pqcrypto.Signer) error {
	if signer == nil {
		return fmt.Errorf("sequencer: nil signer")
	}
	sig, err := signer.Sign(SigningDomain, i.SigningDigest())
	if err != nil {
		return err
	}
	i.Signature = sig
	return nil
}

// Validate checks the intent's structural invariants. It deliberately does not
// verify the signature; that happens before the OCC check.
func (i *PushIntent) Validate() error {
	if i == nil {
		return fmt.Errorf("%w: nil intent", ErrInvalidIntent)
	}
	if strings.TrimSpace(i.RepoID) == "" {
		return fmt.Errorf("%w: repo_id is required", ErrInvalidIntent)
	}
	if strings.TrimSpace(i.Branch) == "" {
		return fmt.Errorf("%w: branch is required", ErrInvalidIntent)
	}
	if len(i.Deltas) == 0 {
		return fmt.Errorf("%w: at least one delta is required", ErrInvalidIntent)
	}
	if len(i.Deltas) > MaxDeltasPerIntent {
		return fmt.Errorf("%w: %d deltas exceeds limit %d", ErrInvalidIntent, len(i.Deltas), MaxDeltasPerIntent)
	}
	if len(i.Author) > MaxAuthorBytes {
		return fmt.Errorf("%w: author is too long", ErrInvalidIntent)
	}
	if len(i.RequestID) > MaxRequestIDBytes {
		return fmt.Errorf("%w: request_id is too long", ErrInvalidIntent)
	}
	seen := make(map[string]struct{}, len(i.Deltas))
	for _, d := range i.Deltas {
		if err := validatePath(d.CanonicalPath); err != nil {
			return err
		}
		if _, ok := seen[d.CanonicalPath]; ok {
			return fmt.Errorf("%w: duplicate path %q", ErrInvalidIntent, d.CanonicalPath)
		}
		seen[d.CanonicalPath] = struct{}{}
		switch d.Op {
		case DeltaAdd, DeltaModify, DeltaDelete:
		default:
			return fmt.Errorf("%w: invalid op %d for %q", ErrInvalidIntent, d.Op, d.CanonicalPath)
		}
		if d.Op != DeltaDelete {
			if strings.TrimSpace(d.BlobDigest) == "" {
				return fmt.Errorf("%w: blob digest is required for %q", ErrInvalidIntent, d.CanonicalPath)
			}
			if len(d.BlobDigest) > MaxDigestBytes {
				return fmt.Errorf("%w: blob digest is too long for %q", ErrInvalidIntent, d.CanonicalPath)
			}
		}
		if d.Mode > 0o7777 {
			return fmt.Errorf("%w: mode 0%o is out of range for %q", ErrInvalidIntent, d.Mode, d.CanonicalPath)
		}
	}
	return nil
}

func validatePath(path string) error {
	if path == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidIntent)
	}
	if len(path) > MaxPathBytes {
		return fmt.Errorf("%w: path is too long", ErrInvalidIntent)
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("%w: path contains NUL", ErrInvalidIntent)
	}
	if strings.HasPrefix(path, "/") {
		return fmt.Errorf("%w: absolute path %q", ErrInvalidIntent, path)
	}
	for _, part := range strings.Split(path, "/") {
		switch part {
		case "", ".", "..":
			return fmt.Errorf("%w: non-canonical path %q", ErrInvalidIntent, path)
		}
	}
	return nil
}

// Resource limits. They bound memory and WAL record size.
const (
	MaxDeltasPerIntent = 100_000
	MaxPathBytes       = 4096
	MaxDigestBytes     = 256
	MaxAuthorBytes     = 512
	MaxRequestIDBytes  = 256
)
