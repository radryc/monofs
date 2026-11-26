package logengine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeRetentionPolicy struct {
	retention map[string]time.Duration
	shortest  time.Duration
}

func (f fakeRetentionPolicy) Retention(partition string, _ Signal) (time.Duration, bool) {
	value, ok := f.retention[partition]
	return value, ok
}

func (f fakeRetentionPolicy) MinRetention(_ Signal) (time.Duration, bool) {
	return f.shortest, f.shortest > 0
}

func TestPolicyRetentionDeletesOnlyFullyExpiredChunks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(filepath.Join(dir, "remote")), Config{
		LocalCacheDir: filepath.Join(dir, "cache"),
		ChunkDuration: 5 * time.Minute,
	})
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	ingest := func(chunkID string, age time.Duration, partitions ...string) {
		t.Helper()
		records := make([]LogRecord, 0, len(partitions))
		for _, partition := range partitions {
			records = append(records, LogRecord{
				Timestamp:  now.Add(-age),
				Service:    "svc",
				RawMessage: "retention " + partition,
				Labels:     map[string]string{"guardian.partition": partition},
			})
		}
		if err := engine.IngestLogs(ctx, chunkID, records); err != nil {
			t.Fatal(err)
		}
	}
	ingest("chunk-p1-old", 48*time.Hour, "p1")
	ingest("chunk-p2-new", 2*time.Hour, "p2")
	ingest("chunk-mixed-old", 48*time.Hour, "p1", "p2")

	policy := fakeRetentionPolicy{
		retention: map[string]time.Duration{
			"p1": 24 * time.Hour,
			"p2": 7 * 24 * time.Hour,
		},
		shortest: 24 * time.Hour,
	}
	engine.runRetentionOnceWithPolicy(ctx, now, policy, 0)

	paths, err := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(paths, "\n")
	if strings.Contains(joined, "chunk-p1-old") {
		t.Fatalf("expired p1 chunk was not deleted: %v", paths)
	}
	if !strings.Contains(joined, "chunk-p2-new") {
		t.Fatalf("retained p2 chunk was deleted: %v", paths)
	}
	if !strings.Contains(joined, "chunk-mixed-old") {
		t.Fatalf("mixed chunk with a retained partition was deleted: %v", paths)
	}
}

func TestPolicyRetentionGlobalFallback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(filepath.Join(dir, "remote")), Config{
		LocalCacheDir: filepath.Join(dir, "cache"),
		ChunkDuration: 5 * time.Minute,
	})
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	if err := engine.IngestLogs(ctx, "chunk-fallback", []LogRecord{{
		Timestamp:  now.Add(-48 * time.Hour),
		Service:    "svc",
		RawMessage: "fallback",
		Labels:     map[string]string{"guardian.partition": "p1"},
	}}); err != nil {
		t.Fatal(err)
	}
	engine.runRetentionOnceWithPolicy(ctx, now, nil, 24*time.Hour)
	paths, err := engine.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 0 {
		t.Fatalf("fallback retention left chunks: %v", paths)
	}
}
