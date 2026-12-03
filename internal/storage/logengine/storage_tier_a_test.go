package logengine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type tierAErrStore struct {
	readErr error
	listErr error
	writeTo string
}

func (s *tierAErrStore) Write(_ context.Context, path string, reader io.Reader) error {
	if s.writeTo != "" {
		return os.WriteFile(s.writeTo, nil, 0o644)
	}
	return nil
}
func (s *tierAErrStore) Read(context.Context, string) (io.ReadSeekCloser, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return nil, ErrGhostChunk
}
func (s *tierAErrStore) ListChunks(context.Context, string) ([]string, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return nil, nil
}
func (s *tierAErrStore) Delete(context.Context, string) error { return nil }

func TestEnsureLocalParquetTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	remote := t.TempDir()
	store := NewMockS3Store(remote)
	if err := store.Write(ctx, "chunks/logs/chunk-1/segment.parquet", strings.NewReader("payload")); err != nil {
		t.Fatal(err)
	}
	cached := NewCachedStore(store, t.TempDir())

	if _, err := cached.EnsureLocalParquet(ctx, ""); err == nil {
		t.Fatal("expected invalid empty path error")
	}
	if _, err := cached.EnsureLocalParquet(ctx, "chunks/../escape"); err == nil {
		t.Fatal("expected traversal rejection")
	}

	// Local path provider returns the object directly.
	local, err := cached.EnsureLocalParquet(ctx, "chunks/logs/chunk-1/segment.parquet")
	if err != nil {
		t.Fatalf("local path: %v", err)
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatalf("local parquet missing: %v", err)
	}

	// Missing object behind the local provider is a ghost chunk.
	if _, err := cached.EnsureLocalParquet(ctx, "chunks/logs/missing/segment.parquet"); !errors.Is(err, ErrGhostChunk) {
		t.Fatalf("missing object error = %v", err)
	}

	// Without a local provider the object is downloaded into the cache once.
	downloadDir := t.TempDir()
	downloaded := NewCachedStore(&stubObjectStore{reads: map[string]string{
		"chunks/logs/chunk-1/segment.parquet": "parquet-bytes",
	}}, downloadDir)
	path, err := downloaded.EnsureLocalParquet(ctx, "chunks/logs/chunk-1/segment.parquet")
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "parquet-bytes" {
		t.Fatalf("downloaded content = %q, %v", data, err)
	}
	// Second call reuses the cached copy.
	if again, err := downloaded.EnsureLocalParquet(ctx, "chunks/logs/chunk-1/segment.parquet"); err != nil || again != path {
		t.Fatalf("cached path = %q, %v", again, err)
	}

	// Cache directory not configured.
	noCache := NewCachedStore(&stubObjectStore{reads: map[string]string{"x": "y"}}, "")
	if _, err := noCache.EnsureLocalParquet(ctx, "chunks/logs/chunk-1/segment.parquet"); err == nil {
		t.Fatal("expected missing local cache dir error")
	}

	// Read failure propagates.
	failing := NewCachedStore(&tierAErrStore{readErr: errors.New("read down")}, t.TempDir())
	if _, err := failing.EnsureLocalParquet(ctx, "chunks/logs/chunk-1/segment.parquet"); err == nil {
		t.Fatal("expected read failure")
	}
}

func TestSweepParquetCacheTierA(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "parquet")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(cacheDir, "old.parquet")
	freshPath := filepath.Join(cacheDir, "fresh.parquet")
	for _, path := range []string{oldPath, freshPath} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * parquetCacheTTL)
	if err := os.Chtimes(oldPath, old, old); err != nil {
		t.Fatal(err)
	}

	store := NewCachedStore(&stubObjectStore{}, dir)
	store.sweepParquetCache(cacheDir)
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old parquet not swept: %v", err)
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Fatalf("fresh parquet removed: %v", err)
	}

	// A second immediate call is rate-limited and does nothing.
	store.sweepParquetCache(cacheDir)
	store.sweepParquetCache(filepath.Join(dir, "does-not-exist"))
}

func TestListChunkPathsWalkTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	store := NewMockS3Store(dir)

	mkdirs := []string{
		"chunks/logs/2026/10/23/12/chunk-legacy",
		"chunks/logs/partition=p1/date=2026-10-23/hour=12/chunk-p1",
		"chunks/logs/chunk-flat",
	}
	for _, path := range mkdirs {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(path)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cached := NewCachedStore(store, t.TempDir())

	paths, err := cached.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(paths) != 3 {
		t.Fatalf("paths = %v", paths)
	}

	// A bounded range uses the hourly bucket prefix instead of the recursive
	// walk. Include the hour before the range start to absorb skew.
	from := time.Date(2026, 10, 23, 12, 5, 0, 0, time.UTC)
	to := from.Add(10 * time.Minute)
	paths, err = cached.ListChunkPaths(ctx, SignalLogs, from, to)
	if err != nil {
		t.Fatalf("bounded: %v", err)
	}
	if len(paths) != 3 {
		t.Fatalf("bounded paths = %v", paths)
	}

	// Out-of-range queries prune both layouts by the chunk ID timestamp.
	outFrom := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if paths, err = cached.ListChunkPaths(ctx, SignalLogs, outFrom, outFrom.Add(time.Hour)); err != nil {
		t.Fatalf("out of range: %v", err)
	}
	// Flat legacy chunks have no timestamp in their ID and are always kept;
	// the timestamped layouts are pruned.
	if len(paths) != 1 || paths[0] != "chunk-flat" {
		t.Fatalf("out of range paths = %v", paths)
	}
}

func TestListChunkPathsRangeBucketsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	store := NewMockS3Store(dir)
	from := time.Date(2026, 10, 23, 12, 5, 0, 0, time.UTC)
	to := from.Add(10 * time.Minute)
	bucket := chunkBucketStart(from)
	for _, path := range []string{
		"chunks/logs/partition=p1/date=" + bucket.Format(chunkDateLayout) + "/hour=" + bucket.Format(chunkHourLayout) + "/chunk-id",
		"chunks/logs/2026/10/23/12/chunk-legacy",
	} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(path)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cached := NewCachedStore(store, t.TempDir())
	paths, err := cached.ListChunkPaths(ctx, SignalLogs, from, to)
	if err != nil {
		t.Fatalf("bucketed range: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
	foundPartition := false
	for _, path := range paths {
		if strings.Contains(path, "partition=p1") {
			foundPartition = true
		}
	}
	if !foundPartition {
		t.Fatalf("partition path missing: %v", paths)
	}
}

func TestListChunkPathsErrorsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir())
	if _, err := store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected root list error")
	}
}

func TestWalkTimeBucketsErrorTierA(t *testing.T) {
	t.Parallel()
	store := NewCachedStore(&tierAErrStore{listErr: errors.New("list down")}, t.TempDir())
	if err := store.walkTimeBuckets(context.Background(), "chunks/logs", "2026", 1, func(string) {}); err == nil {
		t.Fatal("expected walk error")
	}
}

func TestCacheTrimAndStaleTierA(t *testing.T) {
	t.Parallel()

	store := NewCachedStore(&stubObjectStore{}, t.TempDir())
	now := time.Now()
	for i := 0; i < maxManifestCacheEntries+2; i++ {
		store.manifests[filepath.FromSlash("chunks/logs/chunk-"+strings.Repeat("x", i))] = manifestCacheEntry{
			expiresAt: now.Add(time.Duration(i) * time.Second),
		}
	}
	store.trimManifestsLocked()
	if len(store.manifests) != maxManifestCacheEntries {
		t.Fatalf("manifests = %d", len(store.manifests))
	}

	for i := 0; i < maxSeriesIndexCacheEntries+2; i++ {
		store.series[filepath.FromSlash("chunks/metrics/chunk-"+strings.Repeat("y", i))] = seriesIndexCacheEntry{
			expiresAt: now.Add(time.Duration(i) * time.Second),
		}
	}
	store.trimSeriesIndexLocked()
	if len(store.series) != maxSeriesIndexCacheEntries {
		t.Fatalf("series = %d", len(store.series))
	}

	// A stale chunk listing is removed and refetched.
	store.chunks["chunks/logs"] = chunkListCacheEntry{chunkIDs: []string{"stale"}, expiresAt: now.Add(-time.Minute)}
	store.nextSweep = now.Add(-time.Minute)
	store.pruneExpiredLocked(now)
	if _, ok := store.chunks["chunks/logs"]; ok {
		t.Fatal("expired chunk listing not pruned")
	}
	if !store.nextSweep.After(now) {
		t.Fatal("nextSweep not advanced")
	}

	// ListChunks removes the stale entry before refetching.
	store.chunks["chunks/logs"] = chunkListCacheEntry{chunkIDs: []string{"stale"}, expiresAt: now.Add(-time.Minute)}
	if _, err := store.ListChunks(context.Background(), "chunks/logs"); err != nil {
		t.Fatalf("list: %v", err)
	}
	// The empty normalized prefix bypasses the cache entirely.
	if _, err := store.ListChunks(context.Background(), "///"); err != nil {
		t.Fatalf("empty prefix: %v", err)
	}
}

func TestCachedStoreReadIndexTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	archive := buildTarGz(t, []tarEntry{
		{name: "index/", typeflag: tar.TypeDir},
		{name: "index/data", content: "bluge"},
	})
	remote := &stubObjectStore{reads: map[string]string{
		"chunks/logs/chunk-1/search.index.tar.gz": string(archive),
		"chunks/logs/chunk-1/segment.parquet":     "parquet",
	}}
	local := t.TempDir()
	store := NewCachedStore(remote, local)

	// Non-index reads pass through.
	rc, err := store.Read(ctx, "chunks/logs/chunk-1/segment.parquet")
	if err != nil {
		t.Fatalf("passthrough: %v", err)
	}
	_ = rc.Close()

	// Index reads extract the archive and deliberately return an error that
	// points callers at GetLocalIndexPath.
	if _, err := store.Read(ctx, "chunks/logs/chunk-1/search.index.tar.gz"); err == nil || !strings.Contains(err.Error(), "GetLocalIndexPath") {
		t.Fatalf("index read error = %v", err)
	}
	extracted := filepath.Join(local, "chunks", "logs", "chunk-1", "search.index.tar.gz", "index", "data")
	if data, err := os.ReadFile(extracted); err != nil || string(data) != "bluge" {
		t.Fatalf("extracted data = %q, %v", data, err)
	}
	// The second read hits the local cache and still returns the sentinel error.
	if _, err := store.Read(ctx, "chunks/logs/chunk-1/search.index.tar.gz"); err == nil {
		t.Fatal("expected sentinel error on cache hit")
	}

	// Extraction failures surface as errors.
	bad := NewCachedStore(&stubObjectStore{reads: map[string]string{
		"chunks/logs/bad/search.index.tar.gz": "not-a-gzip",
	}}, t.TempDir())
	if _, err := bad.Read(ctx, "chunks/logs/bad/search.index.tar.gz"); err == nil {
		t.Fatal("expected extraction error")
	}
}

func TestExtractTarGzTierA(t *testing.T) {
	t.Parallel()

	if err := extractTarGz(strings.NewReader("not gzip"), t.TempDir()); err == nil {
		t.Fatal("expected gzip error")
	}

	archive := buildTarGz(t, []tarEntry{{name: "../escape", content: "x"}})
	if err := extractTarGz(bytes.NewReader(archive), t.TempDir()); err == nil || !strings.Contains(err.Error(), "escapes destination") {
		t.Fatalf("zip slip error = %v", err)
	}

	// A truncated tar stream is reported.
	gz := buildTarGz(t, []tarEntry{{name: "file", content: "data"}})
	if err := extractTarGz(bytes.NewReader(gz[:len(gz)/2]), t.TempDir()); err == nil {
		t.Fatal("expected truncated tar error")
	}
}

type tarEntry struct {
	name     string
	typeflag byte
	content  string
}

func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Mode: 0o644, Typeflag: entry.typeflag}
		if entry.typeflag == tar.TypeReg || entry.typeflag == 0 {
			header.Size = int64(len(entry.content))
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatalf("write header: %v", err)
		}
		if header.Size > 0 {
			if _, err := tw.Write([]byte(entry.content)); err != nil {
				t.Fatalf("write content: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestBucketHelpersTierA(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{"2026": true, "20": true, "2a": false, "abcd": false}
	for name, want := range cases {
		if got := isTimeBucketName(name, len(name)); got != want {
			t.Fatalf("isTimeBucketName(%q) = %v, want %v", name, got, want)
		}
	}
	if !isTimeBucketName("12", 2) || isTimeBucketName("1", 2) || isTimeBucketName("123", 2) {
		t.Fatal("width check failed")
	}
	if got := partitionDir("a/b c"); got != "partition=a_b_c" {
		t.Fatalf("partitionDir = %q", got)
	}
	if got := partitionDir("..."); got != "partition=_unpartitioned" {
		t.Fatalf("partitionDir dots = %q", got)
	}
	if got := relativeChunkPath("chunk-1", time.Time{}, "p1"); got != "chunk-1" {
		t.Fatalf("zero min time path = %q", got)
	}
	if got := FormatTimePrefixedChunkID(time.Time{}, time.Time{}, "chunk-1"); got != "chunk-1" {
		t.Fatalf("zero prefixed id = %q", got)
	}
	minT := time.Unix(0, 100).UTC()
	maxT := time.Unix(0, 200).UTC()
	id := FormatTimePrefixedChunkID(minT, maxT, "chunk-1")
	if again := FormatTimePrefixedChunkID(minT, maxT, id); again != id {
		t.Fatalf("double prefixing = %q", again)
	}
	if _, _, ok := ParseChunkTimeRangeFromID("chunk-bad"); ok {
		t.Fatal("malformed native id accepted")
	}
	if _, _, ok := ParseChunkTimeRangeFromID("ts_abc_123"); ok {
		t.Fatal("malformed ts id accepted")
	}
	if _, _, ok := ParseChunkTimeRangeFromID("compact-only"); ok {
		t.Fatal("malformed compact id accepted")
	}
	if _, _, ok := ParseChunkTimeRangeFromID("plain"); ok {
		t.Fatal("unknown id accepted")
	}
}
