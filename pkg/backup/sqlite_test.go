package backup

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVacuumInto(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is not installed")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "kestrel.db")
	if out, err := exec.Command("sqlite3", dbPath,
		`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT);
		 INSERT INTO items (name) VALUES ('a'), ('b');`).CombinedOutput(); err != nil {
		t.Fatalf("seed sqlite: %v: %s", err, out)
	}
	out := filepath.Join(dir, "snapshots", "kestrel.db")
	if err := VacuumInto(context.Background(), dbPath, out); err != nil {
		t.Fatal(err)
	}
	res, err := exec.Command("sqlite3", out, "SELECT COUNT(*) FROM items;").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(res)) != "2" {
		t.Fatalf("count=%q", res)
	}
	// A second snapshot replaces the first deterministically.
	if err := VacuumInto(context.Background(), dbPath, out); err != nil {
		t.Fatalf("second vacuum: %v", err)
	}
}
