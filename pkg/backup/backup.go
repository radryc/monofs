// Package backup implements the backup manifest, verification, restore
// ordering, and RTO/RPO catalog for the Strata backup product.
package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/radryc/monofs/internal/pqcrypto"
)

// Encryption describes the backup encryption.
type Encryption struct {
	Algorithm string `json:"algorithm"` // pq-mlkem|age|kms
	KeyID     string `json:"keyId,omitempty"`
}

// Retention is the backup retention policy.
type Retention struct {
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
}

// Validate checks the retention policy.
func (r Retention) Validate() error {
	if r.Daily < 0 || r.Weekly < 0 || r.Monthly < 0 {
		return fmt.Errorf("backup: retention counts must not be negative")
	}
	if r.Daily == 0 && r.Weekly == 0 && r.Monthly == 0 {
		return fmt.Errorf("backup: retention requires at least one bucket")
	}
	return nil
}

// UnitSnapshot is one component's backup.
type UnitSnapshot struct {
	Name      string            `json:"name"`
	Path      string            `json:"path,omitempty"`     // path relative to the backup root
	Method    string            `json:"method"`             // checkpoint|prefix|sqlite|wal
	Revision  string            `json:"revision,omitempty"` // CAS revision for prefix snapshots
	Objects   int               `json:"objects,omitempty"`
	Checksums map[string]string `json:"checksums,omitempty"` // path -> sha256 hex
}

// Validate checks one unit.
func (u UnitSnapshot) Validate() error {
	if u.Name == "" {
		return fmt.Errorf("backup: unit name is required")
	}
	if u.Method == "" {
		return fmt.Errorf("backup: unit %q method is required", u.Name)
	}
	if u.Objects < 0 {
		return fmt.Errorf("backup: unit %q objects must not be negative", u.Name)
	}
	return nil
}

// Manifest is the backup manifest.
type Manifest struct {
	Version      int                       `json:"version"`
	ID           string                    `json:"id"`
	CreatedAt    time.Time                 `json:"createdAt"`
	Units        []UnitSnapshot            `json:"units"`
	Encryption   Encryption                `json:"encryption"`
	Retention    Retention                 `json:"retention"`
	PreviousID   string                    `json:"previousId,omitempty"`
	PreviousHash string                    `json:"previousHash,omitempty"`
	Signature    *pqcrypto.HybridSignature `json:"signature,omitempty"`
}

// Validate checks a manifest.
func (m *Manifest) Validate() error {
	if m.Version == 0 {
		m.Version = 1
	}
	if m.ID == "" {
		return fmt.Errorf("backup: manifest id is required")
	}
	if len(m.Units) == 0 {
		return fmt.Errorf("backup: manifest %q has no units", m.ID)
	}
	seen := map[string]struct{}{}
	for _, unit := range m.Units {
		if err := unit.Validate(); err != nil {
			return err
		}
		if _, ok := seen[unit.Name]; ok {
			return fmt.Errorf("backup: duplicate unit %q", unit.Name)
		}
		seen[unit.Name] = struct{}{}
	}
	if m.Encryption.Algorithm == "" {
		return fmt.Errorf("backup: manifest %q requires an encryption algorithm", m.ID)
	}
	return m.Retention.Validate()
}

// Hash returns the canonical SHA-256 of the manifest, used to chain backups.
func (m Manifest) Hash() (string, error) {
	canonical := struct {
		Version      int
		ID           string
		CreatedAt    time.Time
		Units        []UnitSnapshot
		Encryption   Encryption
		Retention    Retention
		PreviousID   string
		PreviousHash string
	}{m.Version, m.ID, m.CreatedAt, m.Units, m.Encryption, m.Retention, m.PreviousID, m.PreviousHash}
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	return Checksum(data), nil
}

// Checksum returns the hex SHA-256 of data.
func Checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// BlobReader reads a backed-up object by logical path.
type BlobReader interface {
	ReadBlob(ctx context.Context, path string) ([]byte, error)
}

// VerifyManifest re-reads every recorded checksum and fails on any mismatch.
func VerifyManifest(ctx context.Context, m Manifest, reader BlobReader) error {
	if err := m.Validate(); err != nil {
		return err
	}
	for _, unit := range m.Units {
		paths := make([]string, 0, len(unit.Checksums))
		for path := range unit.Checksums {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			data, err := reader.ReadBlob(ctx, path)
			if err != nil {
				return fmt.Errorf("backup: read %s: %w", path, err)
			}
			if got := Checksum(data); got != unit.Checksums[path] {
				return fmt.Errorf("backup: checksum mismatch for %s", path)
			}
		}
	}
	return nil
}

// RestoreOrder is the dependency order for a restore.
var RestoreOrder = []string{"object-store", "metadata", "logengine", "guardian-state", "app-stores"}

// RTO is the recovery objective for one component.
type RTO struct {
	Component string        `json:"component"`
	RPO       time.Duration `json:"rpo"`
	RTO       time.Duration `json:"rto"`
	Method    string        `json:"method"`
	Cadence   string        `json:"cadence"`
}

// Catalog is the published RTO/RPO catalog.
var Catalog = []RTO{
	{Component: "monofs-metadata", RPO: 15 * time.Minute, RTO: time.Hour, Method: "checkpoint + replica", Cadence: "monthly"},
	{Component: "monofs-content", RPO: 0, RTO: 2 * time.Hour, Method: "object store + manifest", Cadence: "quarterly"},
	{Component: "guardian-state", RPO: 15 * time.Minute, RTO: time.Hour, Method: "prefix snapshot", Cadence: "monthly"},
	{Component: "kestrel", RPO: time.Hour, RTO: 30 * time.Minute, Method: "sqlite backup + ledger", Cadence: "quarterly"},
	{Component: "agent", RPO: 24 * time.Hour, RTO: time.Hour, Method: "sqlite backup", Cadence: "quarterly"},
	{Component: "audit", RPO: 0, RTO: 4 * time.Hour, Method: "wal + anchor", Cadence: "quarterly"},
}

// Lookup returns the catalog entry for a component.
func Lookup(component string) (RTO, bool) {
	for _, entry := range Catalog {
		if entry.Component == component {
			return entry, true
		}
	}
	return RTO{}, false
}

// VerifyChain checks that each manifest links to the previous one by id and
// hash. Manifests must be ordered oldest to newest.
func VerifyChain(manifests []Manifest) error {
	var previous *Manifest
	for i := range manifests {
		current := manifests[i]
		if previous != nil {
			if current.PreviousID != previous.ID {
				return fmt.Errorf("backup: manifest %s links to %q, want %q", current.ID, current.PreviousID, previous.ID)
			}
			hash, err := previous.Hash()
			if err != nil {
				return err
			}
			if current.PreviousHash != hash {
				return fmt.Errorf("backup: manifest %s has a stale previous hash", current.ID)
			}
		}
		previous = &current
	}
	return nil
}
