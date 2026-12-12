package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func seedUnit(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildManifestChecksums(t *testing.T) {
	root := t.TempDir()
	seedUnit(t, root, "guardian/a.yaml", "alpha")
	seedUnit(t, root, "guardian/b.yaml", "beta")
	manifest, err := BuildManifest(root, "m1", []UnitSource{{Name: "guardian-state", Path: "guardian"}},
		Encryption{Algorithm: "age"}, Retention{Daily: 7}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Units) != 1 || manifest.Units[0].Objects != 2 {
		t.Fatalf("units = %+v", manifest.Units)
	}
	if manifest.Units[0].Checksums["guardian/a.yaml"] != Checksum([]byte("alpha")) {
		t.Fatalf("checksums = %+v", manifest.Units[0].Checksums)
	}
	if _, err := BuildManifest(root, "m1", []UnitSource{{Name: "missing", Path: "nope"}},
		Encryption{Algorithm: "age"}, Retention{Daily: 1}, time.Now()); err == nil {
		t.Fatal("missing unit should fail")
	}
}

func TestSchedulerRunOnceAndPrune(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(t.TempDir(), "manifests")
	seedUnit(t, root, "guardian/a.yaml", "alpha")
	clock := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	scheduler := &Scheduler{
		Root: root, OutputDir: out, IDPrefix: "nightly",
		Units:      []UnitSource{{Name: "guardian-state", Path: "guardian"}},
		Encryption: Encryption{Algorithm: "age"},
		Retention:  Retention{Daily: 1},
		Keep:       2,
		Now:        func() time.Time { return clock },
	}
	for i := 0; i < 4; i++ {
		manifest, err := scheduler.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if _, err := os.Stat(filepath.Join(out, manifest.ID+".json")); err != nil {
			t.Fatalf("manifest not written: %v", err)
		}
		clock = clock.Add(time.Hour)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("kept %d manifests, want 2", len(entries))
	}
	if entries[len(entries)-1].Name() < entries[0].Name() {
		t.Fatalf("expected newest manifests to remain: %v", entries)
	}
}

func TestSchedulerVerifyFailureDoesNotWrite(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(t.TempDir(), "manifests")
	seedUnit(t, root, "guardian/a.yaml", "alpha")
	scheduler := &Scheduler{
		Root: root, OutputDir: out,
		Units:      []UnitSource{{Name: "guardian-state", Path: "guardian"}},
		Encryption: Encryption{Algorithm: "age"},
		Retention:  Retention{Daily: 1},
		Verify: func(context.Context, Manifest) error {
			return os.ErrPermission
		},
	}
	if _, err := scheduler.RunOnce(context.Background()); err == nil {
		t.Fatal("expected verify failure")
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Fatalf("manifest written despite verify failure: %v", entries)
	}
}

func TestFSReaderRejectsTraversal(t *testing.T) {
	reader := FSReader{Root: t.TempDir()}
	if _, err := reader.ReadBlob(context.Background(), "../etc/passwd"); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("err = %v", err)
	}
}

func TestSchedulerChain(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(t.TempDir(), "manifests")
	seedUnit(t, root, "guardian/a.yaml", "alpha")
	clock := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	scheduler := &Scheduler{
		Root: root, OutputDir: out, IDPrefix: "nightly",
		Units:      []UnitSource{{Name: "guardian-state", Path: "guardian"}},
		Encryption: Encryption{Algorithm: "age"},
		Retention:  Retention{Daily: 7},
		Now:        func() time.Time { return clock },
	}
	var manifests []Manifest
	for i := 0; i < 3; i++ {
		manifest, err := scheduler.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, manifest)
		clock = clock.Add(time.Hour)
	}
	if manifests[1].PreviousID != manifests[0].ID || manifests[2].PreviousID != manifests[1].ID {
		t.Fatalf("chain ids = %+v", manifests)
	}
	if err := VerifyChain(manifests); err != nil {
		t.Fatalf("verify chain: %v", err)
	}
	tampered := append([]Manifest(nil), manifests...)
	tampered[1].PreviousHash = "deadbeef"
	if err := VerifyChain(tampered); err == nil {
		t.Fatal("tampered chain should fail")
	}
}
