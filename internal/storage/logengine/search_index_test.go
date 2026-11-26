package logengine

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/sse"
)

func newSSETestEngine(t *testing.T, dir string) *LogEngine {
	t.Helper()
	provider, err := sse.NewStaticKeyProvider("default", bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return New(NewMockS3Store(filepath.Join(dir, "remote")), Config{
		LocalCacheDir: filepath.Join(dir, "cache"),
		ChunkDuration: 5 * time.Minute,
		SearchIndex: &SearchIndexConfig{
			Keys:      provider,
			Tenant:    "default",
			NgramSize: 3,
		},
	})
}

func TestLogEngineSearchIndexWrittenAndUsed(t *testing.T) {
	ctx := context.Background()
	engine := newSSETestEngine(t, t.TempDir())
	base := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	logs := []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "payment declined for invoice 2026"},
		{Timestamp: base.Add(time.Second), Service: "svc", RawMessage: "payment accepted"},
		{Timestamp: base.Add(2 * time.Second), Service: "svc", RawMessage: "invoice 2025 paid"},
	}
	if err := engine.IngestLogs(ctx, "chunk-sse", logs); err != nil {
		t.Fatal(err)
	}

	paths, err := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 {
		t.Fatalf("chunk paths = %v", paths)
	}
	manifest, err := engine.store.ReadManifest(ctx, SignalLogs, paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SearchIndexVersion != 1 {
		t.Fatalf("search index version = %d, want 1", manifest.SearchIndexVersion)
	}

	records, err := engine.QueryLogs(ctx, `{service="svc"} |= "invoice"`, "", time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("contains query returned %d records, want 2: %+v", len(records), records)
	}

	regexRecords, err := engine.QueryLogs(ctx, `{service="svc"} |~ "inv.*2026"`, "", time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(regexRecords) != 1 || regexRecords[0].RawMessage != "payment declined for invoice 2026" {
		t.Fatalf("regex query = %+v", regexRecords)
	}
}

func TestLogEngineSearchIndexMissingFallsBack(t *testing.T) {
	ctx := context.Background()
	engine := newSSETestEngine(t, t.TempDir())
	base := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	logs := []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "payment declined for invoice 2026"},
		{Timestamp: base.Add(time.Second), Service: "svc", RawMessage: "payment accepted"},
	}
	if err := engine.IngestLogs(ctx, "chunk-missing-sse", logs); err != nil {
		t.Fatal(err)
	}
	paths, err := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.store.Delete(ctx, filepath.ToSlash(filepath.Join("chunks", string(SignalLogs), paths[0], "search.sse"))); err != nil {
		t.Fatal(err)
	}

	records, err := engine.QueryLogs(ctx, `{service="svc"} |= "invoice"`, "", time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("fallback query returned %d records, want 1", len(records))
	}
}

func TestLogEngineSearchIndexDisabled(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(filepath.Join(dir, "remote")), Config{
		LocalCacheDir: filepath.Join(dir, "cache"),
		ChunkDuration: 5 * time.Minute,
	})
	base := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-no-sse", []LogRecord{
		{Timestamp: base, Service: "svc", RawMessage: "invoice 2026"},
	}); err != nil {
		t.Fatal(err)
	}
	paths, err := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := engine.store.ReadManifest(ctx, SignalLogs, paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SearchIndexVersion != 0 {
		t.Fatalf("search index version = %d, want 0", manifest.SearchIndexVersion)
	}
	records, err := engine.QueryLogs(ctx, `{service="svc"} |= "invoice"`, "", time.Time{}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("query returned %d records, want 1", len(records))
	}
}
