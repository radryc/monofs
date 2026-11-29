package logengine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"time"
)

// SearchBackfillOptions controls BackfillSearchIndex.
type SearchBackfillOptions struct {
	// Force rebuilds segments even when the manifest already records an index.
	Force bool
	// Limit bounds the number of chunks inspected. Zero means no limit.
	Limit int
}

// SearchBackfillResult summarizes a backfill run.
type SearchBackfillResult struct {
	Scanned int
	Indexed int
	Skipped int
	Failed  int
}

// BackfillSearchIndex builds search.sse for existing log chunks that do not
// have one. It is idempotent and can run while the node serves queries.
func (e *LogEngine) BackfillSearchIndex(ctx context.Context, opts SearchBackfillOptions) (SearchBackfillResult, error) {
	var result SearchBackfillResult
	if e == nil || e.ingester == nil || e.ingester.search == nil {
		return result, fmt.Errorf("logengine search index is not configured")
	}
	paths, err := e.store.ListChunkPaths(ctx, SignalLogs, time.Time{}, time.Time{})
	if err != nil {
		return result, fmt.Errorf("list log chunks for search backfill: %w", err)
	}
	observer := beginQueryPathObservation(SignalLogs)
	defer observer.finish()

	for _, chunkPath := range paths {
		if opts.Limit > 0 && result.Scanned >= opts.Limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Scanned++

		manifest, err := e.store.ReadManifest(ctx, SignalLogs, chunkPath)
		if err != nil {
			if errors.Is(err, ErrGhostChunk) {
				continue
			}
			result.Failed++
			log.Printf("logengine search backfill: read manifest %s: %v", chunkPath, err)
			continue
		}
		if !opts.Force && manifest.SearchIndexVersion == searchIndexVersion {
			result.Skipped++
			continue
		}

		var logs []LogRecord
		dataPath := filepath.Join("chunks", string(SignalLogs), chunkPath, chunkDataFileName)
		if err := e.query.scanLogParquet(ctx, dataPath, nil, compiledLogQuery{}, time.Time{}, time.Time{}, observer, func(record LogRecord) error {
			logs = append(logs, record)
			return nil
		}); err != nil {
			if errors.Is(err, ErrGhostChunk) {
				continue
			}
			result.Failed++
			log.Printf("logengine search backfill: scan %s: %v", chunkPath, err)
			continue
		}
		if err := e.ingester.search.IndexLogs(ctx, "backfill", chunkPath, manifest, logs); err != nil {
			result.Failed++
			log.Printf("logengine search backfill: index %s: %v", chunkPath, err)
			continue
		}
		manifest.SearchIndexVersion = searchIndexVersion
		if err := e.ingester.writeMetadata(ctx, filepath.Join("chunks", string(SignalLogs), chunkPath, "metadata.json"), manifest); err != nil {
			result.Failed++
			log.Printf("logengine search backfill: write manifest %s: %v", chunkPath, err)
			continue
		}
		result.Indexed++
	}
	return result, nil
}
