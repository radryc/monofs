package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestoreIsolated(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "monofs", "meta"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "monofs", "meta", "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "kestrel", "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "kestrel", "db", "b.sqlite"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := BuildManifest(root, "backup-1", []UnitSource{
		{Name: "kestrel", Path: "kestrel"},
		{Name: "monofs", Path: "monofs"},
	}, Encryption{Algorithm: "age"}, Retention{Daily: 7}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	result, err := Restore(context.Background(), manifest, root, target, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Units) != 2 {
		t.Fatalf("units=%+v", result.Units)
	}
	data, err := os.ReadFile(filepath.Join(target, "monofs", "meta", "a.txt"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("restored data=%q err=%v", data, err)
	}
	if _, err := Restore(context.Background(), manifest, root, target, RestoreOptions{}); err == nil {
		t.Fatal("non-empty target restored without --force")
	}
	if _, err := Restore(context.Background(), manifest, root, target, RestoreOptions{Force: true}); err != nil {
		t.Fatalf("force restore: %v", err)
	}
}
