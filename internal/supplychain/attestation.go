package supplychain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Attestation is the durable record for one image digest.
type Attestation struct {
	Version      int         `json:"version"`
	Tenant       string      `json:"tenant"`
	Repo         string      `json:"repo"`
	Digest       string      `json:"digest"`
	SBOM         *SBOM       `json:"sbom,omitempty"`
	Scan         *ScanReport `json:"scan,omitempty"`
	Signature    string      `json:"signature,omitempty"`
	Provenance   string      `json:"provenance,omitempty"`
	PolicyDigest string      `json:"policyDigest,omitempty"`
	Decision     Decision    `json:"decision"`
	CreatedAt    time.Time   `json:"createdAt"`
}

// Store persists attestations by digest.
type Store interface {
	Save(ctx context.Context, att Attestation) error
	Load(ctx context.Context, tenant, repo, digest string) (*Attestation, error)
}

// MemoryStore is an in-memory Store for tests and local development.
type MemoryStore struct {
	mu    sync.Mutex
	items map[string]Attestation
}

// NewMemoryStore creates an empty attestation store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{items: map[string]Attestation{}}
}

func attestationKey(tenant, repo, digest string) string {
	return tenant + "\x00" + repo + "\x00" + digest
}

// Save implements Store.
func (m *MemoryStore) Save(_ context.Context, att Attestation) error {
	if strings.TrimSpace(att.Digest) == "" {
		return fmt.Errorf("supplychain: attestation digest is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[attestationKey(att.Tenant, att.Repo, att.Digest)] = att
	return nil
}

// Load implements Store.
func (m *MemoryStore) Load(_ context.Context, tenant, repo, digest string) (*Attestation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	att, ok := m.items[attestationKey(tenant, repo, digest)]
	if !ok {
		return nil, nil
	}
	return &att, nil
}

// BlobWriter is the minimal storage surface the path store needs. It is
// implemented by the MonoFS file store in the pipeline worker.
type BlobWriter interface {
	WriteBlob(ctx context.Context, logicalPath string, data []byte) error
	ReadBlob(ctx context.Context, logicalPath string) ([]byte, error)
}

// PathStore persists attestations as JSON under
// <root>/<tenant>/<repo>/<digest>/attestation.json.
type PathStore struct {
	Writer BlobWriter
	Root   string
}

// NewPathStore builds a path-based attestation store.
func NewPathStore(writer BlobWriter, root string) *PathStore {
	return &PathStore{Writer: writer, Root: root}
}

func (s *PathStore) path(tenant, repo, digest string) string {
	root := strings.Trim(strings.TrimSpace(s.Root), "/")
	if root == "" {
		root = "supplychain"
	}
	return "/" + root + "/" + tenant + "/" + repo + "/" + digest + "/attestation.json"
}

// Save implements Store.
func (s *PathStore) Save(ctx context.Context, att Attestation) error {
	if strings.TrimSpace(att.Digest) == "" {
		return fmt.Errorf("supplychain: attestation digest is required")
	}
	data, err := json.Marshal(att)
	if err != nil {
		return err
	}
	return s.Writer.WriteBlob(ctx, s.path(att.Tenant, att.Repo, att.Digest), data)
}

// Load implements Store.
func (s *PathStore) Load(ctx context.Context, tenant, repo, digest string) (*Attestation, error) {
	data, err := s.Writer.ReadBlob(ctx, s.path(tenant, repo, digest))
	if err != nil {
		return nil, err
	}
	var att Attestation
	if err := json.Unmarshal(data, &att); err != nil {
		return nil, fmt.Errorf("supplychain: decode attestation: %w", err)
	}
	return &att, nil
}
