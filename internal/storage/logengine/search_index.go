package logengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/RoaringBitmap/roaring"
	"github.com/radryc/monofs/internal/storage/logquery"
	"github.com/radryc/sse"
)

// SearchIndexConfig enables encrypted candidate indexing for log chunks.
type SearchIndexConfig struct {
	// Keys resolves the per-tenant search key. Nil disables the index.
	Keys sse.KeyProvider
	// Tenant is the logical tenant used for key derivation. Default "default".
	Tenant string
	// NgramSize enables regex/substring candidate generation. Zero disables it.
	NgramSize int
	// TokenizerVersion is written into segments. Default 1.
	TokenizerVersion uint16
}

type searchIndex struct {
	engine *sse.Engine
	tenant string
	store  *searchSegmentStore
}

// searchIndexVersion is written to chunk manifests when search.sse is present.
const searchIndexVersion = 1

// searchPlan wraps the library plan so the rest of logengine does not depend
// on the sse package.
type searchPlan struct {
	plan sse.Plan
}

func newSearchIndex(store *CachedStore, cfg *SearchIndexConfig) *searchIndex {
	if cfg == nil || cfg.Keys == nil {
		return nil
	}
	tenant := strings.TrimSpace(cfg.Tenant)
	if tenant == "" {
		tenant = "default"
	}
	segmentStore := &searchSegmentStore{store: store, tenant: tenant}
	engine, err := sse.New(sse.Config{
		Keys:             cfg.Keys,
		Store:            segmentStore,
		NgramSize:        cfg.NgramSize,
		TokenizerVersion: cfg.TokenizerVersion,
	})
	if err != nil {
		log.Printf("logengine search index disabled: %v", err)
		return nil
	}
	return &searchIndex{engine: engine, tenant: tenant, store: segmentStore}
}

// IndexLogs writes the index segment for one log chunk. The caller must pass
// the same sorted slice that was written to Parquet; document IDs are row
// indexes.
func (s *searchIndex) IndexLogs(ctx context.Context, op, chunkPath string, manifest ChunkManifest, logs []LogRecord) (err error) {
	started := time.Now()
	defer func() {
		status := "ok"
		if err != nil {
			status = "error"
		}
		logengineSearchIndexBuildTotal.WithLabelValues(op, status).Inc()
		logengineSearchIndexBuildDurationSeconds.WithLabelValues(op).Observe(time.Since(started).Seconds())
	}()
	if s == nil || s.engine == nil || len(logs) == 0 {
		return nil
	}
	ref := sse.SegmentRef{
		Tenant:    s.tenant,
		Partition: chunkPartition(manifest.Partitions),
		Signal:    sse.SignalLogs,
		ID:        chunkPath,
		From:      manifest.MinTime,
		To:        manifest.MaxTime,
	}
	docs := make([]sse.Document, len(logs))
	for i := range logs {
		docs[i] = sse.Document{ID: uint32(i), Text: logs[i].RawMessage}
	}
	return s.engine.IndexDocuments(ctx, ref, docs)
}

// PlanLineFilters builds a candidate plan from the most selective positive
// line filter. A single safe filter is enough to narrow the scan; the exact
// query still applies every filter after decryption.
func (s *searchIndex) PlanLineFilters(ctx context.Context, filters []logquery.LineFilter) (*searchPlan, error) {
	if s == nil || s.engine == nil {
		return nil, nil
	}
	best := -1
	for i, filter := range filters {
		if filter.Op != "|=" && filter.Op != "|~" {
			continue
		}
		if strings.TrimSpace(filter.Value) == "" {
			continue
		}
		if best < 0 || len(filter.Value) > len(filters[best].Value) {
			best = i
		}
	}
	if best < 0 {
		logengineSearchPlanTotal.WithLabelValues("none", "safe").Inc()
		return nil, nil
	}
	kind := "regex"
	expr := filters[best].Value
	if filters[best].Op == "|=" {
		kind = "substring"
		expr = regexp.QuoteMeta(expr)
	}
	plan, err := s.engine.PlanRegex(ctx, sse.Scope{
		Tenant: s.tenant,
		Signal: sse.SignalLogs,
	}, expr)
	if err != nil {
		logengineSearchPlanTotal.WithLabelValues(kind, "error").Inc()
		return nil, err
	}
	if !plan.Safe {
		logengineSearchPlanTotal.WithLabelValues(kind, "unsafe").Inc()
		return nil, nil
	}
	logengineSearchPlanTotal.WithLabelValues(kind, "safe").Inc()
	return &searchPlan{plan: plan}, nil
}

// CandidateRows returns the row bitmap for one chunk, or an error when the
// chunk has no usable index. Callers must fall back to a scan on error.
func (s *searchIndex) CandidateRows(ctx context.Context, candidate candidateChunk, plan searchPlan) (bitmap *roaring.Bitmap, err error) {
	started := time.Now()
	defer func() {
		result := "hit"
		if err != nil {
			result = "fallback"
			logengineSearchFallbackTotal.WithLabelValues(searchFallbackReason(err)).Inc()
		}
		logengineSearchQueryDurationSeconds.WithLabelValues(result).Observe(time.Since(started).Seconds())
	}()
	if s == nil || s.engine == nil {
		return nil, fmt.Errorf("logengine search index is disabled")
	}
	ref := sse.SegmentRef{
		Tenant:    s.tenant,
		Partition: chunkPartition(candidate.manifest.Partitions),
		Signal:    sse.SignalLogs,
		ID:        candidate.chunkID,
		From:      candidate.manifest.MinTime,
		To:        candidate.manifest.MaxTime,
	}
	found, err := s.engine.CandidatesFor(ctx, ref, plan.plan)
	if err != nil {
		return nil, err
	}
	bitmap = roaring.New()
	for _, row := range found.Rows {
		bitmap.Add(row)
	}
	logengineSearchCandidatesTotal.Add(float64(bitmap.GetCardinality()))
	return bitmap, nil
}

func searchFallbackReason(err error) string {
	switch {
	case errors.Is(err, sse.ErrSegmentNotFound):
		return "missing"
	case errors.Is(err, sse.ErrCorruptSegment):
		return "corrupt"
	case errors.Is(err, sse.ErrIncompatibleSegment):
		return "incompatible"
	case errors.Is(err, sse.ErrUnsafePlan):
		return "unsafe"
	default:
		return "error"
	}
}

// searchSegmentStore adapts the logengine object store to sse.SegmentStore.
// Segments live beside the Parquet data as <chunk>/search.sse.
type searchSegmentStore struct {
	store  *CachedStore
	tenant string
}

func (s *searchSegmentStore) segmentPath(ref sse.SegmentRef) (string, error) {
	if ref.Signal != sse.SignalLogs {
		return "", fmt.Errorf("logengine search index only supports logs, got %q", ref.Signal)
	}
	id := strings.Trim(strings.ReplaceAll(ref.ID, "\\", "/"), "/")
	if id == "" || filepath.IsAbs(id) {
		return "", fmt.Errorf("invalid chunk path %q", ref.ID)
	}
	for _, part := range strings.Split(id, "/") {
		if part == ".." || part == "." || part == "" {
			return "", fmt.Errorf("invalid chunk path %q", ref.ID)
		}
	}
	return filepath.ToSlash(filepath.Join("chunks", string(SignalLogs), id, "search.sse")), nil
}

func (s *searchSegmentStore) Put(ctx context.Context, ref sse.SegmentRef, data []byte) error {
	path, err := s.segmentPath(ref)
	if err != nil {
		return err
	}
	return s.store.Write(ctx, path, bytes.NewReader(data))
}

func (s *searchSegmentStore) Get(ctx context.Context, ref sse.SegmentRef) ([]byte, error) {
	path, err := s.segmentPath(ref)
	if err != nil {
		return nil, err
	}
	rc, err := s.store.Read(ctx, path)
	if err != nil {
		if errors.Is(err, ErrGhostChunk) || errors.Is(err, os.ErrNotExist) {
			return nil, sse.ErrSegmentNotFound
		}
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (s *searchSegmentStore) Delete(ctx context.Context, ref sse.SegmentRef) error {
	path, err := s.segmentPath(ref)
	if err != nil {
		return err
	}
	return s.store.Delete(ctx, path)
}

func (s *searchSegmentStore) List(ctx context.Context, scope sse.Scope) ([]sse.SegmentRef, error) {
	if scope.Tenant != s.tenant {
		return nil, nil
	}
	if scope.Signal != sse.SignalAny && scope.Signal != sse.SignalLogs {
		return nil, nil
	}
	paths, err := s.store.ListChunkPaths(ctx, SignalLogs, scope.From, scope.To)
	if err != nil {
		return nil, err
	}
	out := make([]sse.SegmentRef, 0, len(paths))
	for _, path := range paths {
		manifest, err := s.store.ReadManifest(ctx, SignalLogs, path)
		if err != nil {
			if errors.Is(err, ErrGhostChunk) {
				continue
			}
			return nil, err
		}
		partition := chunkPartition(manifest.Partitions)
		if len(scope.Partitions) > 0 && partition != "" && partition != "_mixed" && !sseContainsString(scope.Partitions, partition) {
			continue
		}
		out = append(out, sse.SegmentRef{
			Tenant:    s.tenant,
			Partition: partition,
			Signal:    sse.SignalLogs,
			ID:        path,
			From:      manifest.MinTime,
			To:        manifest.MaxTime,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].From.Equal(out[j].From) {
			return out[i].From.Before(out[j].From)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func sseContainsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
