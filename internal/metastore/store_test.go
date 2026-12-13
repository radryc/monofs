package metastore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "db"), Options{
		CacheSize:    1 << 20,
		MemTableSize: 1 << 20,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	return store
}

func TestOpenRejectsInvalidDirectory(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if store, err := Open(file, Options{CacheSize: 1 << 20, MemTableSize: 1 << 20}); err == nil {
		_ = store.Close()
		t.Fatal("Open accepted a regular file as the database directory")
	}
}

func TestPutGetDelete(t *testing.T) {
	store := openTestStore(t)

	if err := store.Update(func(tx Tx) error {
		if err := tx.Put("bucket", []byte("a"), []byte("1"), 0); err != nil {
			return err
		}
		if err := tx.Put("bucket", []byte("b"), []byte("2"), 0); err != nil {
			return err
		}
		return tx.Put("other", []byte("a"), []byte("3"), 0)
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if err := store.View(func(tx Tx) error {
		got, err := tx.Get("bucket", []byte("a"))
		if err != nil {
			return err
		}
		if string(got) != "1" {
			t.Fatalf("Get(a) = %q", got)
		}
		got, err = tx.Get("other", []byte("a"))
		if err != nil || string(got) != "3" {
			t.Fatalf("Get(other/a) = (%q, %v)", got, err)
		}
		if _, err := tx.Get("bucket", []byte("missing")); !errors.Is(err, ErrKeyNotFound) {
			t.Fatalf("Get(missing) = %v, want ErrKeyNotFound", err)
		}
		if _, err := tx.Get("empty-bucket", []byte("a")); !errors.Is(err, ErrKeyNotFound) {
			t.Fatalf("Get(empty bucket) = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	if err := store.Update(func(tx Tx) error {
		return tx.Delete("bucket", []byte("a"))
	}); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if err := store.View(func(tx Tx) error {
		if _, err := tx.Get("bucket", []byte("a")); !errors.Is(err, ErrKeyNotFound) {
			t.Fatalf("Get(deleted) = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestReadOnlyTxRejectsWrites(t *testing.T) {
	store := openTestStore(t)

	if err := store.View(func(tx Tx) error {
		if err := tx.Put("bucket", []byte("a"), []byte("1"), 0); err == nil {
			t.Fatal("Put on a read-only transaction succeeded")
		}
		if err := tx.Delete("bucket", []byte("a")); err == nil {
			t.Fatal("Delete on a read-only transaction succeeded")
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestUpdateRollsBackOnError(t *testing.T) {
	store := openTestStore(t)

	wantErr := errors.New("abort")
	if err := store.Update(func(tx Tx) error {
		if err := tx.Put("bucket", []byte("a"), []byte("1"), 0); err != nil {
			return err
		}
		return wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("Update error = %v, want %v", err, wantErr)
	}

	if err := store.View(func(tx Tx) error {
		if _, err := tx.Get("bucket", []byte("a")); !errors.Is(err, ErrKeyNotFound) {
			t.Fatalf("rolled-back key is visible: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestScans(t *testing.T) {
	store := openTestStore(t)

	if err := store.Update(func(tx Tx) error {
		for _, kv := range [][2]string{
			{"user:a", "1"}, {"user:b", "2"}, {"user:c", "3"}, {"other:a", "4"},
		} {
			if err := tx.Put("bucket", []byte(kv[0]), []byte(kv[1]), 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if err := store.View(func(tx Tx) error {
		keys, err := tx.GetKeys("bucket")
		if err != nil {
			t.Fatalf("GetKeys: %v", err)
		}
		if len(keys) != 4 {
			t.Fatalf("GetKeys = %v", keys)
		}

		var prefixed []string
		if err := tx.ScanPrefix("bucket", []byte("user:"), func(key, value []byte) error {
			prefixed = append(prefixed, string(key)+"="+string(value))
			return nil
		}); err != nil {
			t.Fatalf("ScanPrefix: %v", err)
		}
		if len(prefixed) != 3 || prefixed[0] != "user:a=1" {
			t.Fatalf("ScanPrefix = %v", prefixed)
		}

		var ranged []string
		if err := tx.ScanRange("bucket", []byte("user:b"), []byte("user:c"), func(key, value []byte) error {
			ranged = append(ranged, string(key))
			return nil
		}); err != nil {
			t.Fatalf("ScanRange: %v", err)
		}
		if len(ranged) != 1 || ranged[0] != "user:b" {
			t.Fatalf("ScanRange = %v", ranged)
		}

		// Empty prefix scans the whole bucket.
		count := 0
		if err := tx.ScanPrefix("bucket", nil, func(key, value []byte) error {
			count++
			return nil
		}); err != nil || count != 4 {
			t.Fatalf("ScanPrefix(empty) = %d, %v", count, err)
		}

		// ErrStopIteration ends the scan without error.
		count = 0
		if err := tx.ScanPrefix("bucket", nil, func(key, value []byte) error {
			count++
			return ErrStopIteration
		}); err != nil || count != 1 {
			t.Fatalf("stop scan = %d, %v", count, err)
		}

		// Other errors are propagated.
		wantErr := errors.New("boom")
		if err := tx.ScanPrefix("bucket", nil, func(key, value []byte) error {
			return wantErr
		}); !errors.Is(err, wantErr) {
			t.Fatalf("scan error = %v, want %v", err, wantErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestUpdateScansSeePendingWrites(t *testing.T) {
	store := openTestStore(t)

	if err := store.Update(func(tx Tx) error {
		return tx.Put("bucket", []byte("committed"), []byte("old"), 0)
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(tx Tx) error {
		return tx.Put("bucket", []byte("deleted"), []byte("gone"), 0)
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.Update(func(tx Tx) error {
		if err := tx.Put("bucket", []byte("pending"), []byte("new"), 0); err != nil {
			return err
		}
		if err := tx.Put("bucket", []byte("committed"), []byte("updated"), 0); err != nil {
			return err
		}
		if err := tx.Delete("bucket", []byte("deleted")); err != nil {
			return err
		}

		seen := map[string]string{}
		if err := tx.ScanRange("bucket", nil, nil, func(key, value []byte) error {
			seen[string(key)] = string(value)
			return nil
		}); err != nil {
			return err
		}
		if seen["pending"] != "new" {
			t.Fatalf("pending write not visible: %v", seen)
		}
		if seen["committed"] != "updated" {
			t.Fatalf("updated write not visible: %v", seen)
		}
		if _, ok := seen["deleted"]; ok {
			t.Fatalf("deleted key still visible: %v", seen)
		}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// The batch committed the visible state.
	if err := store.View(func(tx Tx) error {
		got, err := tx.Get("bucket", []byte("pending"))
		if err != nil || string(got) != "new" {
			t.Fatalf("Get(pending) = (%q, %v)", got, err)
		}
		if _, err := tx.Get("bucket", []byte("deleted")); !errors.Is(err, ErrKeyNotFound) {
			t.Fatalf("deleted key survived commit: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestPrefixScanEntries(t *testing.T) {
	store := openTestStore(t)
	if err := store.Update(func(tx Tx) error {
		for _, k := range []string{"a", "b", "c"} {
			if err := tx.Put("bucket", []byte(k), []byte("v"+k), 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.View(func(tx Tx) error {
		keys, values, err := tx.PrefixScanEntries("bucket", nil, "", 1, 1, true, true)
		if err != nil {
			t.Fatalf("PrefixScanEntries: %v", err)
		}
		if len(keys) != 1 || string(keys[0]) != "b" || len(values) != 1 || string(values[0]) != "vb" {
			t.Fatalf("keys/values = %v/%v", keys, values)
		}

		keys, values, err = tx.PrefixScanEntries("bucket", nil, "", 0, -1, false, true)
		if err != nil || len(keys) != 0 || len(values) != 3 {
			t.Fatalf("values-only scan = %v/%v, %v", keys, values, err)
		}

		if _, _, err := tx.PrefixScanEntries("bucket", nil, "regex", 0, -1, true, true); err == nil {
			t.Fatal("PrefixScanEntries accepted a regex")
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}
}

func TestPrefixUpperBound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   []byte
		want []byte
	}{
		{nil, nil},
		{[]byte{0x01}, []byte{0x02}},
		{[]byte{0x01, 0xff}, []byte{0x02}},
		{[]byte{0xff, 0xff}, nil},
	}
	for _, tt := range tests {
		got := prefixUpperBound(tt.in)
		if !bytes.Equal(got, tt.want) {
			t.Fatalf("prefixUpperBound(%v) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestCheckpointWhileOpen(t *testing.T) {
	store := openTestStore(t)
	if err := store.Update(func(tx Tx) error {
		return tx.Put("bucket", []byte("k"), []byte("v"), 0)
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "checkpoint")
	if err := store.Checkpoint(dir); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("checkpoint entries=%d err=%v", len(entries), err)
	}
	if err := store.Checkpoint(""); err == nil {
		t.Fatal("empty checkpoint directory accepted")
	}
}
