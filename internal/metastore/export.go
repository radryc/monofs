package metastore

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/cockroachdb/pebble"
)

// PrefixEntry is one exported key/value pair from a metadata checkpoint.
type PrefixEntry struct {
	Prefix string `json:"prefix"`
	Key    string `json:"key"`   // base64 of the key bytes after the bucket prefix
	Value  string `json:"value"` // base64
}

// ExportPrefixes opens a Pebble checkpoint read-only and writes newline-delimited
// JSON for every key in the named buckets. It is the CAS snapshot used for
// Guardian's `guardian/` and `guardian-system/` state: the checkpoint is a copy,
// so this never touches the live store.
func ExportPrefixes(dir string, prefixes []string, w io.Writer) (int, error) {
	if strings.TrimSpace(dir) == "" || len(prefixes) == 0 {
		return 0, fmt.Errorf("metastore: checkpoint directory and prefixes are required")
	}
	db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true})
	if err != nil {
		return 0, fmt.Errorf("metastore: open checkpoint: %w", err)
	}
	defer db.Close()

	type bucketPrefix struct {
		name  string
		lower []byte
	}
	encoded := make([]bucketPrefix, 0, len(prefixes))
	for _, prefix := range prefixes {
		lower := append([]byte(strings.TrimSpace(prefix)), 0x00)
		encoded = append(encoded, bucketPrefix{name: strings.TrimSpace(prefix), lower: lower})
	}

	iter, err := db.NewIter(nil)
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	encoder := json.NewEncoder(w)
	count := 0
	for iter.First(); iter.Valid(); iter.Next() {
		key := iter.Key()
		var matched *bucketPrefix
		for i := range encoded {
			if len(key) >= len(encoded[i].lower) && string(key[:len(encoded[i].lower)]) == string(encoded[i].lower) {
				matched = &encoded[i]
				break
			}
		}
		if matched == nil {
			continue
		}
		value, err := iter.ValueAndErr()
		if err != nil {
			return count, err
		}
		entry := PrefixEntry{
			Prefix: matched.name,
			Key:    base64.StdEncoding.EncodeToString(key[len(matched.lower):]),
			Value:  base64.StdEncoding.EncodeToString(value),
		}
		if err := encoder.Encode(entry); err != nil {
			return count, err
		}
		count++
	}
	if err := iter.Error(); err != nil {
		return count, err
	}
	return count, nil
}
