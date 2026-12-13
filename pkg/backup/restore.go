package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RestoreResult is the evidence from one isolated restore.
type RestoreResult struct {
	Version    int            `json:"version"`
	ManifestID string         `json:"manifestId"`
	Target     string         `json:"target"`
	StartedAt  time.Time      `json:"startedAt"`
	Duration   time.Duration  `json:"duration"`
	Units      []RestoredUnit `json:"units"`
}

// RestoredUnit reports one restored unit.
type RestoredUnit struct {
	Name    string `json:"name"`
	Method  string `json:"method"`
	Objects int    `json:"objects"`
	Target  string `json:"target"`
}

// RestoreOptions controls an isolated restore.
type RestoreOptions struct {
	// Force overwrites a non-empty target.
	Force bool
}

// Restore copies a verified manifest into an isolated target directory, in
// dependency order (object store → metadata → logengine → Guardian → apps).
// Every object is re-hashed before and after the copy, so a restore can never
// silently write a corrupt file into the new environment.
func Restore(ctx context.Context, manifest Manifest, root, target string, opts RestoreOptions) (RestoreResult, error) {
	started := time.Now().UTC()
	result := RestoreResult{Version: 1, ManifestID: manifest.ID, Target: target, StartedAt: started}
	if err := manifest.Validate(); err != nil {
		return result, err
	}
	if strings.TrimSpace(root) == "" || strings.TrimSpace(target) == "" {
		return result, fmt.Errorf("backup: restore root and target are required")
	}
	if err := VerifyManifest(ctx, manifest, FSReader{Root: root}); err != nil {
		return result, fmt.Errorf("backup: verify before restore: %w", err)
	}
	byName := map[string]UnitSnapshot{}
	for _, unit := range manifest.Units {
		byName[unit.Name] = unit
	}
	order := make([]UnitSnapshot, 0, len(manifest.Units))
	for _, name := range RestoreOrder {
		if unit, ok := byName[name]; ok {
			order = append(order, unit)
			delete(byName, name)
		}
	}
	rest := make([]string, 0, len(byName))
	for name := range byName {
		rest = append(rest, name)
	}
	sort.Strings(rest)
	for _, name := range rest {
		order = append(order, byName[name])
	}

	for _, unit := range order {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if strings.TrimSpace(unit.Path) == "" {
			return result, fmt.Errorf("backup: unit %q has no path (manifest predates isolated restore)", unit.Name)
		}
		dest := filepath.Join(target, unit.Name)
		entries, _ := os.ReadDir(dest)
		if len(entries) > 0 && !opts.Force {
			return result, fmt.Errorf("backup: target %s is not empty (use --force)", dest)
		}
		if opts.Force {
			_ = os.RemoveAll(dest)
		}
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return result, err
		}
		keys := make([]string, 0, len(unit.Checksums))
		for key := range unit.Checksums {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			source := filepath.Join(root, filepath.FromSlash(key))
			rel := strings.TrimPrefix(filepath.ToSlash(key), strings.TrimSuffix(unit.Path, "/")+"/")
			out := filepath.Join(dest, filepath.FromSlash(rel))
			if !strings.HasPrefix(filepath.Clean(out), filepath.Clean(dest)+string(filepath.Separator)) {
				return result, fmt.Errorf("backup: unit %q path %q escapes the target", unit.Name, key)
			}
			data, err := os.ReadFile(source)
			if err != nil {
				return result, fmt.Errorf("backup: read %s: %w", key, err)
			}
			sum := sha256.Sum256(data)
			if got := hex.EncodeToString(sum[:]); got != unit.Checksums[key] {
				return result, fmt.Errorf("backup: checksum mismatch for %s", key)
			}
			if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
				return result, err
			}
			if err := os.WriteFile(out, data, 0o600); err != nil {
				return result, err
			}
		}
		result.Units = append(result.Units, RestoredUnit{
			Name: unit.Name, Method: unit.Method, Objects: len(unit.Checksums), Target: dest,
		})
	}
	result.Duration = time.Since(started)
	return result, nil
}
