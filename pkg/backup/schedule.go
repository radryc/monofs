package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/radryc/monofs/internal/pqcrypto"
)

// UnitSource is one on-disk unit to snapshot.
type UnitSource struct {
	Name string // catalog name, e.g. "guardian-state"
	Path string // path relative to the backup root
}

// BuildManifest checksums every unit under root and returns a validated
// manifest. It is shared by the CLI and the scheduled worker.
func BuildManifest(root, id string, sources []UnitSource, encryption Encryption, retention Retention, now time.Time) (Manifest, error) {
	manifest := Manifest{
		Version: 1, ID: id, CreatedAt: now.UTC(),
		Encryption: encryption, Retention: retention,
	}
	for _, source := range sources {
		name := strings.TrimSpace(source.Name)
		rel := strings.TrimSpace(source.Path)
		if name == "" || rel == "" {
			return Manifest{}, fmt.Errorf("backup: unit name and path are required")
		}
		checksums, count, err := ChecksumTree(filepath.Join(root, filepath.FromSlash(rel)), filepath.ToSlash(rel))
		if err != nil {
			return Manifest{}, fmt.Errorf("backup: unit %s: %w", name, err)
		}
		manifest.Units = append(manifest.Units, UnitSnapshot{
			Name: name, Path: filepath.ToSlash(rel), Method: "prefix", Objects: count, Checksums: checksums,
		})
	}
	if err := manifest.Validate(); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// ChecksumTree hashes every regular file below root, keyed by logical path.
func ChecksumTree(root, logicalPrefix string) (map[string]string, int, error) {
	checksums := map[string]string{}
	count := 0
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(filepath.Join(logicalPrefix, rel))
		checksums[key] = Checksum(data)
		count++
		return nil
	})
	return checksums, count, err
}

// Scheduler builds, verifies, and prunes backups on a fixed cadence.
type Scheduler struct {
	Root       string
	OutputDir  string
	IDPrefix   string
	Units      []UnitSource
	Encryption Encryption
	Retention  Retention
	// Keep bounds how many manifests remain in OutputDir after a run. Zero
	// keeps everything.
	Keep int
	Now  func() time.Time
	// Verify is optional; when nil the manifest is checked against the source
	// tree using an FS reader.
	Verify func(ctx context.Context, manifest Manifest) error
	// PQSigner is optional; when set, RunOnce signs each manifest with a
	// hybrid Ed25519 + ML-DSA-65 signature before writing it to OutputDir.
	PQSigner *pqcrypto.Signer
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// RunOnce builds, verifies, and persists one manifest, then prunes old files.
func (s *Scheduler) RunOnce(ctx context.Context) (Manifest, error) {
	if strings.TrimSpace(s.Root) == "" {
		return Manifest{}, fmt.Errorf("backup: scheduler root is required")
	}
	if strings.TrimSpace(s.OutputDir) == "" {
		return Manifest{}, fmt.Errorf("backup: scheduler output directory is required")
	}
	now := s.now()
	prefix := strings.TrimSpace(s.IDPrefix)
	if prefix == "" {
		prefix = "backup"
	}
	id := fmt.Sprintf("%s-%s", prefix, now.Format("20060102T150405.000000000Z"))
	manifest, err := BuildManifest(s.Root, id, s.Units, s.Encryption, s.Retention, now)
	if err != nil {
		return Manifest{}, err
	}
	if previous, err := s.latest(); err == nil && previous != nil {
		hash, err := previous.Hash()
		if err != nil {
			return Manifest{}, err
		}
		manifest.PreviousID = previous.ID
		manifest.PreviousHash = hash
	}
	verify := s.Verify
	if verify == nil {
		reader := FSReader{Root: s.Root}
		verify = func(ctx context.Context, manifest Manifest) error {
			return VerifyManifest(ctx, manifest, reader)
		}
	}
	if err := verify(ctx, manifest); err != nil {
		return Manifest{}, fmt.Errorf("backup: verify %s: %w", manifest.ID, err)
	}
	if s.PQSigner != nil {
		if err := SignManifestPQ(s.PQSigner, &manifest); err != nil {
			return Manifest{}, fmt.Errorf("backup: sign %s: %w", manifest.ID, err)
		}
	}
	if err := s.write(manifest); err != nil {
		return Manifest{}, err
	}
	if err := s.Prune(); err != nil {
		return manifest, err
	}
	return manifest, nil
}

func (s *Scheduler) manifestPath(id string) string {
	return filepath.Join(s.OutputDir, id+".json")
}

func (s *Scheduler) write(manifest Manifest) error {
	if err := os.MkdirAll(s.OutputDir, 0o700); err != nil {
		return fmt.Errorf("backup: create output directory: %w", err)
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("backup: encode manifest: %w", err)
	}
	if err := os.WriteFile(s.manifestPath(manifest.ID), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("backup: write manifest: %w", err)
	}
	return nil
}

// latest loads the newest manifest in the output directory.
func (s *Scheduler) latest() (*Manifest, error) {
	entries, err := os.ReadDir(s.OutputDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	sort.Strings(names)
	data, err := os.ReadFile(filepath.Join(s.OutputDir, names[len(names)-1]))
	if err != nil {
		return nil, err
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// Prune removes the oldest manifests beyond Keep. It never removes the newest
// verified manifest even if Keep is zero or smaller than the file count.
func (s *Scheduler) Prune() error {
	if s.Keep <= 0 {
		return nil
	}
	entries, err := os.ReadDir(s.OutputDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		files = append(files, entry.Name())
	}
	if len(files) <= s.Keep {
		return nil
	}
	sort.Strings(files) // ids are timestamp-sortable
	remove := files[:len(files)-s.Keep]
	for _, name := range remove {
		if err := os.Remove(filepath.Join(s.OutputDir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// FSReader reads backed-up objects from a local root.
type FSReader struct{ Root string }

// ReadBlob implements BlobReader and rejects path traversal.
func (r FSReader) ReadBlob(_ context.Context, path string) ([]byte, error) {
	clean := filepath.Clean(filepath.FromSlash(path))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return nil, fmt.Errorf("backup: path %q escapes the backup root", path)
	}
	return os.ReadFile(filepath.Join(r.Root, clean))
}
