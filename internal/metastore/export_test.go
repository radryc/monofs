package metastore

import (
	"bufio"
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestExportPrefixes(t *testing.T) {
	store := openTestStore(t)
	if err := store.Update(func(tx Tx) error {
		for _, item := range []struct{ bucket, key string }{
			{"guardian", "env/dev"}, {"guardian", "partitions/a"}, {"guardian-system", "state"}, {"other", "skip"},
		} {
			if err := tx.Put(item.bucket, []byte(item.key), []byte("v-"+item.key), 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "checkpoint")
	if err := store.Checkpoint(dir); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	count, err := ExportPrefixes(dir, []string{"guardian", "guardian-system"}, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("count=%d", count)
	}
	scanner := bufio.NewScanner(&buf)
	seen := map[string]bool{}
	for scanner.Scan() {
		var entry PrefixEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		seen[entry.Prefix] = true
	}
	if !seen["guardian"] || !seen["guardian-system"] {
		t.Fatalf("prefixes=%v", seen)
	}
}
