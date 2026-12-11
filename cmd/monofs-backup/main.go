// Command monofs-backup builds, verifies, and plans restores from backup
// manifests. It implements the operator-facing part of the P0-10 catalog.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/radryc/monofs/pkg/backup"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "catalog":
		return catalogCommand(args[1:], stdout, stderr)
	case "manifest":
		return manifestCommand(args[1:], stdout, stderr)
	case "verify":
		return verifyCommand(args[1:], stdout, stderr)
	case "restore-plan":
		return restorePlanCommand(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage:
  monofs-backup catalog [--format json]
  monofs-backup manifest --dir DIR --id ID --unit name=path [--unit ...]
      [--encryption age|kms] [--daily 7] [--weekly 4] [--monthly 6] [--out file]
  monofs-backup verify --manifest FILE --dir DIR
  monofs-backup restore-plan --manifest FILE [--format json]
`)
}

func catalogCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("catalog", flag.ContinueOnError)
	flags.SetOutput(stderr)
	format := flags.String("format", "text", "text|json")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(backup.Catalog)
		return 0
	}
	fmt.Fprintf(stdout, "%-20s %-10s %-10s %-28s %s\n", "COMPONENT", "RPO", "RTO", "METHOD", "DRILL CADENCE")
	for _, entry := range backup.Catalog {
		fmt.Fprintf(stdout, "%-20s %-10s %-10s %-28s %s\n", entry.Component, entry.RPO, entry.RTO, entry.Method, entry.Cadence)
	}
	return 0
}

func manifestCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("manifest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", "", "backup root (required)")
	id := flags.String("id", "", "manifest id (required)")
	encryption := flags.String("encryption", "age", "age|kms")
	keyID := flags.String("key-id", "", "encryption key id")
	daily := flags.Int("daily", 7, "daily retention")
	weekly := flags.Int("weekly", 4, "weekly retention")
	monthly := flags.Int("monthly", 6, "monthly retention")
	out := flags.String("out", "", "output file (default stdout)")
	var units stringList
	flags.Var(&units, "unit", "unit name=relative/path (repeatable)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || *id == "" || len(units) == 0 {
		fmt.Fprintln(stderr, "--dir, --id, and at least one --unit are required")
		return 2
	}
	manifest := backup.Manifest{
		Version: 1, ID: *id, CreatedAt: time.Now().UTC(),
		Encryption: backup.Encryption{Algorithm: *encryption, KeyID: *keyID},
		Retention:  backup.Retention{Daily: *daily, Weekly: *weekly, Monthly: *monthly},
	}
	for _, raw := range units {
		name, rel, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(rel) == "" {
			fmt.Fprintf(stderr, "invalid --unit %q (want name=path)\n", raw)
			return 2
		}
		checksums, count, err := checksumTree(filepath.Join(*dir, filepath.FromSlash(rel)), filepath.ToSlash(rel))
		if err != nil {
			fmt.Fprintf(stderr, "unit %s: %v\n", name, err)
			return 1
		}
		manifest.Units = append(manifest.Units, backup.UnitSnapshot{
			Name: strings.TrimSpace(name), Method: "prefix", Objects: count, Checksums: checksums,
		})
	}
	if err := manifest.Validate(); err != nil {
		fmt.Fprintf(stderr, "invalid manifest: %v\n", err)
		return 1
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "encode manifest: %v\n", err)
		return 1
	}
	data = append(data, '\n')
	if *out == "" {
		_, _ = stdout.Write(data)
		return 0
	}
	if err := os.WriteFile(*out, data, 0o600); err != nil {
		fmt.Fprintf(stderr, "write manifest: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "manifest %s written to %s (%d units)\n", manifest.ID, *out, len(manifest.Units))
	return 0
}

func verifyCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("verify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifestPath := flags.String("manifest", "", "manifest file (required)")
	dir := flags.String("dir", "", "backup root (required)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *manifestPath == "" || *dir == "" {
		fmt.Fprintln(stderr, "--manifest and --dir are required")
		return 2
	}
	manifest, err := loadManifest(*manifestPath)
	if err != nil {
		fmt.Fprintf(stderr, "load manifest: %v\n", err)
		return 1
	}
	reader := &fsReader{root: *dir}
	if err := backup.VerifyManifest(context.Background(), *manifest, reader); err != nil {
		fmt.Fprintf(stderr, "verify failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "manifest %s verified (%d units)\n", manifest.ID, len(manifest.Units))
	return 0
}

func restorePlanCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("restore-plan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifestPath := flags.String("manifest", "", "manifest file (required)")
	format := flags.String("format", "text", "text|json")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *manifestPath == "" {
		fmt.Fprintln(stderr, "--manifest is required")
		return 2
	}
	manifest, err := loadManifest(*manifestPath)
	if err != nil {
		fmt.Fprintf(stderr, "load manifest: %v\n", err)
		return 1
	}
	byName := map[string]backup.UnitSnapshot{}
	for _, unit := range manifest.Units {
		byName[unit.Name] = unit
	}
	plan := make([]backup.UnitSnapshot, 0, len(manifest.Units))
	seen := map[string]bool{}
	for _, name := range backup.RestoreOrder {
		if unit, ok := byName[name]; ok {
			plan = append(plan, unit)
			seen[name] = true
		}
	}
	rest := make([]string, 0)
	for name := range byName {
		if !seen[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	for _, name := range rest {
		plan = append(plan, byName[name])
	}
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(plan)
		return 0
	}
	for i, unit := range plan {
		fmt.Fprintf(stdout, "%d. %-20s %s (%d objects)\n", i+1, unit.Name, unit.Method, unit.Objects)
	}
	return 0
}

func checksumTree(root, logicalPrefix string) (map[string]string, int, error) {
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
		checksums[key] = backup.Checksum(data)
		count++
		return nil
	})
	return checksums, count, err
}

func loadManifest(path string) (*backup.Manifest, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var manifest backup.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return &manifest, nil
}

type fsReader struct{ root string }

func (r *fsReader) ReadBlob(_ context.Context, path string) ([]byte, error) {
	clean := filepath.Clean(filepath.FromSlash(path))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return nil, fmt.Errorf("path %q escapes the backup root", path)
	}
	return os.ReadFile(filepath.Join(r.root, clean))
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}
