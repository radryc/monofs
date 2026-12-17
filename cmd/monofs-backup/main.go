// Command monofs-backup builds, verifies, and plans restores from backup
// manifests. It implements the operator-facing part of the P0-10 catalog.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/radryc/monofs/internal/metastore"
	"github.com/radryc/monofs/internal/pqcrypto"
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
	case "restore":
		return restoreCommand(args[1:], stdout, stderr)
	case "worker":
		return workerCommand(args[1:], stdout, stderr)
	case "drill":
		return drillCommand(args[1:], stdout, stderr)
	case "verify-chain":
		return verifyChainCommand(args[1:], stdout, stderr)
	case "upload":
		return uploadCommand(args[1:], stdout, stderr)
	case "guardian-snapshot":
		return guardianSnapshotCommand(args[1:], stdout, stderr)
	case "pq-seal":
		return pqSealCommand(args[1:], stdout, stderr)
	case "pq-open":
		return pqOpenCommand(args[1:], stdout, stderr)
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
      [--encryption pq-mlkem|age|kms] [--pq-signing-key FILE] [--daily 7] [--weekly 4] [--monthly 6] [--out file]
  monofs-backup verify --manifest FILE --dir DIR [--pq-verify-keys FILE]
  monofs-backup restore-plan --manifest FILE [--format json]
  monofs-backup restore --manifest FILE --dir DIR --target DIR [--pq-verify-keys FILE] [--force] [--out report.json]
  monofs-backup worker --dir DIR --out DIR [--unit name=path ...]
      [--sqlite-unit name=/path/to.db ...] [--interval 24h]
      [--keep 10] [--encryption pq-mlkem|age|kms] [--key-id ID] [--pq-signing-key FILE] [--once]
  monofs-backup drill --manifest FILE --dir DIR [--pq-verify-keys FILE] [--secret KEY] [--out file]
  monofs-backup verify-chain --dir MANIFEST_DIR
  monofs-backup upload --dir MANIFEST_DIR --bucket BUCKET [--prefix P]
      [--region R] [--endpoint URL]
      [--object-lock-mode GOVERNANCE|COMPLIANCE --object-lock-until 8760h|RFC3339]
  monofs-backup guardian-snapshot --checkpoint DIR --out FILE
      [--prefix guardian] [--prefix guardian-system]
  monofs-backup pq-seal --pub KEM_PUB_JSON --in FILE --out FILE [--aad STR]
  monofs-backup pq-open --key KEM_PRIV_JSON --in FILE --out FILE [--aad STR]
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
	encryption := flags.String("encryption", "age", "pq-mlkem|age|kms")
	keyID := flags.String("key-id", "", "encryption key id")
	pqSigningKey := flags.String("pq-signing-key", "", "hybrid Ed25519+ML-DSA-65 signing key JSON")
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
		checksums, count, err := backup.ChecksumTree(filepath.Join(*dir, filepath.FromSlash(rel)), filepath.ToSlash(rel))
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
	if strings.TrimSpace(*pqSigningKey) != "" {
		signer, err := pqcrypto.LoadSignerFile(*pqSigningKey)
		if err != nil {
			fmt.Fprintf(stderr, "load pq signing key: %v\n", err)
			return 1
		}
		if err := backup.SignManifestPQ(signer, &manifest); err != nil {
			fmt.Fprintf(stderr, "sign manifest: %v\n", err)
			return 1
		}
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
	pqVerifyKeys := flags.String("pq-verify-keys", "", "hybrid Ed25519+ML-DSA-65 verifier JSON")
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
	if strings.TrimSpace(*pqVerifyKeys) != "" {
		verifier, err := pqcrypto.LoadVerifierFile(*pqVerifyKeys)
		if err != nil {
			fmt.Fprintf(stderr, "load pq verifier keys: %v\n", err)
			return 1
		}
		if err := backup.VerifyManifestSignaturePQ(verifier, *manifest); err != nil {
			fmt.Fprintf(stderr, "verify manifest signature failed: %v\n", err)
			return 1
		}
	}
	reader := backup.FSReader{Root: *dir}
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
	environment := flags.String("environment", "staging", "target environment (staging|production)")
	forceProduction := flags.Bool("force-production", false, "confirm a production restore")
	approvalPath := flags.String("approval", "", "signed restore approval JSON (required for production)")
	approvalKey := flags.String("approval-key", os.Getenv("STRATA_BACKUP_APPROVAL_KEY"), "approval HMAC key (or STRATA_BACKUP_APPROVAL_KEY)")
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
	production := strings.EqualFold(strings.TrimSpace(*environment), "production") || *forceProduction
	if production {
		if !*forceProduction {
			fmt.Fprintln(stderr, "production restore requires --force-production")
			return 1
		}
		if strings.TrimSpace(*approvalPath) == "" || strings.TrimSpace(*approvalKey) == "" {
			fmt.Fprintln(stderr, "production restore requires --approval and STRATA_BACKUP_APPROVAL_KEY")
			return 1
		}
		approval, err := backup.LoadRestoreApproval(*approvalPath)
		if err != nil {
			fmt.Fprintf(stderr, "load approval: %v\n", err)
			return 1
		}
		if err := backup.AuthorizeProductionRestore(approval, *approvalKey, manifest.ID); err != nil {
			fmt.Fprintf(stderr, "production restore denied: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "production restore authorized by %s (%s)\n", approval.Principal, approval.Reason)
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

func restoreCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("restore", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifestPath := flags.String("manifest", "", "manifest file (required)")
	dir := flags.String("dir", "", "backup root (required)")
	target := flags.String("target", "", "isolated restore directory (required)")
	force := flags.Bool("force", false, "overwrite a non-empty target")
	out := flags.String("out", "", "write the restore report JSON here")
	pqVerifyKeys := flags.String("pq-verify-keys", "", "hybrid Ed25519+ML-DSA-65 verifier JSON")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *manifestPath == "" || *dir == "" || *target == "" {
		fmt.Fprintln(stderr, "--manifest, --dir, and --target are required")
		return 2
	}
	manifest, err := loadManifest(*manifestPath)
	if err != nil {
		fmt.Fprintf(stderr, "load manifest: %v\n", err)
		return 1
	}
	if strings.TrimSpace(*pqVerifyKeys) != "" {
		verifier, err := pqcrypto.LoadVerifierFile(*pqVerifyKeys)
		if err != nil {
			fmt.Fprintf(stderr, "load pq verifier keys: %v\n", err)
			return 1
		}
		if err := backup.VerifyManifestSignaturePQ(verifier, *manifest); err != nil {
			fmt.Fprintf(stderr, "verify manifest signature failed: %v\n", err)
			return 1
		}
	}
	result, err := backup.Restore(context.Background(), *manifest, *dir, *target, backup.RestoreOptions{Force: *force})
	if err != nil {
		fmt.Fprintf(stderr, "restore: %v\n", err)
		return 1
	}
	for _, unit := range result.Units {
		fmt.Fprintf(stdout, "restored %-20s %3d objects -> %s\n", unit.Name, unit.Objects, unit.Target)
	}
	fmt.Fprintf(stdout, "restored %d units in %s\n", len(result.Units), result.Duration.Round(time.Millisecond))
	if *out != "" {
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "encode report: %v\n", err)
			return 1
		}
		if err := os.WriteFile(*out, append(data, '\n'), 0o600); err != nil {
			fmt.Fprintf(stderr, "write report: %v\n", err)
			return 1
		}
	}
	return 0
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

func verifyChainCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("verify-chain", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", "", "directory of manifest JSON files (required)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" {
		fmt.Fprintln(stderr, "--dir is required")
		return 2
	}
	entries, err := os.ReadDir(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "read manifests: %v\n", err)
		return 1
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	manifests := make([]backup.Manifest, 0, len(names))
	for _, name := range names {
		manifest, err := loadManifest(filepath.Join(*dir, name))
		if err != nil {
			fmt.Fprintf(stderr, "load %s: %v\n", name, err)
			return 1
		}
		manifests = append(manifests, *manifest)
	}
	if err := backup.VerifyChain(manifests); err != nil {
		fmt.Fprintf(stderr, "chain invalid: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "verified chain of %d manifests\n", len(manifests))
	return 0
}

func guardianSnapshotCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("guardian-snapshot", flag.ContinueOnError)
	flags.SetOutput(stderr)
	checkpoint := flags.String("checkpoint", "", "metadata checkpoint directory (required)")
	out := flags.String("out", "", "output NDJSON file (default stdout)")
	var prefixes stringList
	flags.Var(&prefixes, "prefix", "bucket prefix to export (default guardian, guardian-system)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *checkpoint == "" {
		fmt.Fprintln(stderr, "--checkpoint is required")
		return 2
	}
	if len(prefixes) == 0 {
		prefixes = stringList{"guardian", "guardian-system"}
	}
	target := stdout
	var file *os.File
	if *out != "" {
		var err error
		file, err = os.Create(*out)
		if err != nil {
			fmt.Fprintf(stderr, "create snapshot: %v\n", err)
			return 1
		}
		defer file.Close()
		target = file
	}
	count, err := metastore.ExportPrefixes(*checkpoint, prefixes, target)
	if err != nil {
		fmt.Fprintf(stderr, "snapshot: %v\n", err)
		return 1
	}
	if *out != "" {
		fmt.Fprintf(stdout, "exported %d Guardian state keys -> %s\n", count, *out)
	}
	return 0
}

func uploadCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("upload", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", "", "directory of manifests/reports (required)")
	bucket := flags.String("bucket", "", "S3 bucket (required)")
	prefix := flags.String("prefix", "strata-backups/", "object key prefix")
	region := flags.String("region", os.Getenv("AWS_REGION"), "AWS region")
	endpoint := flags.String("endpoint", os.Getenv("AWS_ENDPOINT_URL_S3"), "S3 endpoint (for MinIO or local testing)")
	lockMode := flags.String("object-lock-mode", "", "GOVERNANCE|COMPLIANCE (enables Object Lock)")
	lockUntil := flags.String("object-lock-until", "", "retention as a Go duration (8760h) or RFC3339 timestamp")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || *bucket == "" {
		fmt.Fprintln(stderr, "--dir and --bucket are required")
		return 2
	}
	var until time.Time
	if strings.TrimSpace(*lockUntil) != "" {
		if parsed, err := time.Parse(time.RFC3339, *lockUntil); err == nil {
			until = parsed
		} else if duration, err := time.ParseDuration(*lockUntil); err == nil {
			until = time.Now().UTC().Add(duration)
		} else {
			fmt.Fprintf(stderr, "invalid --object-lock-until %q\n", *lockUntil)
			return 2
		}
	}
	uploaded, err := backup.UploadFiles(context.Background(), backup.UploadOptions{
		Dir: *dir, Bucket: *bucket, Prefix: *prefix, Region: *region,
		Endpoint: *endpoint, ObjectLockMode: *lockMode, ObjectLockUntil: until,
	})
	if err != nil {
		fmt.Fprintf(stderr, "upload: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "uploaded %d objects to s3://%s/%s\n", uploaded, *bucket, *prefix)
	return 0
}

func drillCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("drill", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifestPath := flags.String("manifest", "", "manifest file (required)")
	dir := flags.String("dir", "", "backup root (required)")
	secret := flags.String("secret", "", "HMAC signing secret")
	out := flags.String("out", "", "drill result JSON (default stdout)")
	pqVerifyKeys := flags.String("pq-verify-keys", "", "hybrid Ed25519+ML-DSA-65 verifier JSON")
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
	if strings.TrimSpace(*pqVerifyKeys) != "" {
		verifier, err := pqcrypto.LoadVerifierFile(*pqVerifyKeys)
		if err != nil {
			fmt.Fprintf(stderr, "load pq verifier keys: %v\n", err)
			return 1
		}
		if err := backup.VerifyManifestSignaturePQ(verifier, *manifest); err != nil {
			fmt.Fprintf(stderr, "verify manifest signature failed: %v\n", err)
			return 1
		}
	}
	result := backup.RunDrill(context.Background(), *manifest, backup.FSReader{Root: *dir}, time.Now().UTC())
	if *secret != "" {
		if err := result.Sign(*secret); err != nil {
			fmt.Fprintf(stderr, "sign drill: %v\n", err)
			return 1
		}
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "encode drill: %v\n", err)
		return 1
	}
	data = append(data, '\n')
	if *out != "" {
		if err := os.WriteFile(*out, data, 0o600); err != nil {
			fmt.Fprintf(stderr, "write drill: %v\n", err)
			return 1
		}
	}
	if *out == "" {
		_, _ = stdout.Write(data)
	} else {
		fmt.Fprintf(stdout, "drill %s: passed=%v rto=%s -> %s\n", result.ManifestID, result.Passed, result.RTO.Round(time.Millisecond), *out)
	}
	if !result.Passed {
		return 1
	}
	return 0
}

func workerCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("worker", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", "", "backup root (required)")
	out := flags.String("out", "", "manifest output directory (required)")
	idPrefix := flags.String("id-prefix", "backup", "manifest id prefix")
	encryption := flags.String("encryption", "age", "pq-mlkem|age|kms")
	keyID := flags.String("key-id", "", "encryption key id")
	pqSigningKey := flags.String("pq-signing-key", "", "hybrid Ed25519+ML-DSA-65 signing key JSON")
	daily := flags.Int("daily", 7, "daily retention")
	weekly := flags.Int("weekly", 4, "weekly retention")
	monthly := flags.Int("monthly", 6, "monthly retention")
	interval := flags.Duration("interval", 24*time.Hour, "run interval")
	keep := flags.Int("keep", 10, "manifests to keep (0 = keep all)")
	once := flags.Bool("once", false, "run once and exit")
	notifyURL := flags.String("notify-url", os.Getenv("STRATA_BACKUP_SENTINEL_URL"), "doctor-sentinel URL for failure alerts")
	notifyToken := flags.String("notify-token", os.Getenv("STRATA_BACKUP_SENTINEL_TOKEN"), "doctor-sentinel bearer token")
	var units stringList
	flags.Var(&units, "unit", "unit name=relative/path (repeatable)")
	var sqliteUnits stringList
	flags.Var(&sqliteUnits, "sqlite-unit", "name=/path/to.db SQLite database snapshotted with VACUUM INTO (repeatable)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || *out == "" || (len(units) == 0 && len(sqliteUnits) == 0) {
		fmt.Fprintln(stderr, "--dir, --out, and at least one --unit or --sqlite-unit are required")
		return 2
	}
	sources := make([]backup.UnitSource, 0, len(units)+len(sqliteUnits))
	for _, raw := range units {
		name, rel, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(rel) == "" {
			fmt.Fprintf(stderr, "invalid --unit %q (want name=path)\n", raw)
			return 2
		}
		sources = append(sources, backup.UnitSource{Name: strings.TrimSpace(name), Path: rel})
	}
	type sqliteSource struct{ name, path string }
	sqlites := make([]sqliteSource, 0, len(sqliteUnits))
	for _, raw := range sqliteUnits {
		name, path, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(path) == "" {
			fmt.Fprintf(stderr, "invalid --sqlite-unit %q (want name=path)\n", raw)
			return 2
		}
		sqlites = append(sqlites, sqliteSource{name: strings.TrimSpace(name), path: strings.TrimSpace(path)})
	}
	var pqSigner *pqcrypto.Signer
	if strings.TrimSpace(*pqSigningKey) != "" {
		var err error
		pqSigner, err = pqcrypto.LoadSignerFile(*pqSigningKey)
		if err != nil {
			fmt.Fprintf(stderr, "load pq signing key: %v\n", err)
			return 1
		}
	}
	scheduler := &backup.Scheduler{
		Root: *dir, OutputDir: *out, IDPrefix: *idPrefix,
		Units:      sources,
		Encryption: backup.Encryption{Algorithm: *encryption, KeyID: *keyID},
		Retention:  backup.Retention{Daily: *daily, Weekly: *weekly, Monthly: *monthly},
		Keep:       *keep,
		PQSigner:   pqSigner,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runOnce := func() bool {
		units := append([]backup.UnitSource(nil), sources...)
		for _, db := range sqlites {
			rel := filepath.ToSlash(filepath.Join("sqlite", db.name+".db"))
			if err := backup.VacuumInto(ctx, db.path, filepath.Join(*dir, filepath.FromSlash(rel))); err != nil {
				fmt.Fprintf(stderr, "sqlite snapshot %s failed: %v\n", db.name, err)
				postBackupAlert(*notifyURL, *notifyToken, db.name, err)
				return false
			}
			units = append(units, backup.UnitSource{Name: db.name, Path: rel})
		}
		scheduler.Units = units
		manifest, err := scheduler.RunOnce(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "backup run failed: %v\n", err)
			postBackupAlert(*notifyURL, *notifyToken, *idPrefix, err)
			return false
		}
		fmt.Fprintf(stdout, "backup %s verified (%d units) -> %s\n", manifest.ID, len(manifest.Units), filepath.Join(*out, manifest.ID+".json"))
		return true
	}
	ok := runOnce()
	if *once {
		if !ok {
			return 1
		}
		return 0
	}
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
			if !runOnce() {
				ok = false
			}
		}
	}
}

// postBackupAlert sends the Alertmanager-compatible failure alert to Sentinel.
// Notification is best-effort: the backup run already failed, and a delivery
// error must not mask that.
func postBackupAlert(rawURL, token, id string, runErr error) {
	if strings.TrimSpace(rawURL) == "" || runErr == nil {
		return
	}
	body, err := json.Marshal([]map[string]any{{
		"labels": map[string]string{
			"alertname": "BackupFailed", "severity": "critical",
			"partition": "__backup__", "tenant": "default",
		},
		"annotations": map[string]string{
			"summary":     "Strata backup run failed",
			"description": fmt.Sprintf("backup %q failed: %v", id, runErr),
		},
		"startsAt": time.Now().UTC().Format(time.RFC3339),
	}})
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(rawURL, "/")+"/api/v2/alerts", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

func pqSealCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("pq-seal", flag.ContinueOnError)
	flags.SetOutput(stderr)
	pubPath := flags.String("pub", "", "X25519+ML-KEM-768 public key JSON (required)")
	inPath := flags.String("in", "", "plaintext input file (required)")
	outPath := flags.String("out", "", "sealed output file (required)")
	aad := flags.String("aad", "", "optional additional authenticated data")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *pubPath == "" || *inPath == "" || *outPath == "" {
		fmt.Fprintln(stderr, "--pub, --in, and --out are required")
		return 2
	}
	pub, err := pqcrypto.LoadKEMPublicKeyFile(*pubPath)
	if err != nil {
		fmt.Fprintf(stderr, "load KEM public key: %v\n", err)
		return 1
	}
	plain, err := os.ReadFile(filepath.Clean(*inPath))
	if err != nil {
		fmt.Fprintf(stderr, "read input: %v\n", err)
		return 1
	}
	sealed, err := backup.SealBlobPQ(pub, []byte(*aad), plain)
	if err != nil {
		fmt.Fprintf(stderr, "seal: %v\n", err)
		return 1
	}
	if err := os.WriteFile(*outPath, sealed, 0o600); err != nil {
		fmt.Fprintf(stderr, "write output: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "sealed %d bytes with X25519+ML-KEM-768 (%s) -> %s\n", len(plain), pub.KeyID, *outPath)
	return 0
}

func pqOpenCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("pq-open", flag.ContinueOnError)
	flags.SetOutput(stderr)
	keyPath := flags.String("key", "", "X25519+ML-KEM-768 private key JSON (required)")
	inPath := flags.String("in", "", "sealed input file (required)")
	outPath := flags.String("out", "", "decrypted output file (required)")
	aad := flags.String("aad", "", "optional additional authenticated data")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *keyPath == "" || *inPath == "" || *outPath == "" {
		fmt.Fprintln(stderr, "--key, --in, and --out are required")
		return 2
	}
	key, err := pqcrypto.LoadKEMKeyFile(*keyPath)
	if err != nil {
		fmt.Fprintf(stderr, "load KEM private key: %v\n", err)
		return 1
	}
	sealed, err := os.ReadFile(filepath.Clean(*inPath))
	if err != nil {
		fmt.Fprintf(stderr, "read sealed input: %v\n", err)
		return 1
	}
	plain, err := backup.OpenBlobPQ(key, []byte(*aad), sealed)
	if err != nil {
		fmt.Fprintf(stderr, "open: %v\n", err)
		return 1
	}
	if err := os.WriteFile(*outPath, plain, 0o600); err != nil {
		fmt.Fprintf(stderr, "write output: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "opened %d bytes -> %s\n", len(plain), *outPath)
	return 0
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}
