package logengine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"time"
)

// RetentionPolicy resolves the effective retention for a partition and signal.
// A miss means the caller should use the configured fallback.
type RetentionPolicy interface {
	Retention(partition string, signal Signal) (time.Duration, bool)
	// MinRetention returns the shortest configured retention for a signal so a
	// pass can bound its chunk listing.
	MinRetention(signal Signal) (time.Duration, bool)
}

// RetentionResult summarizes one per-signal retention pass.
type RetentionResult struct {
	ChunksDeleted   int
	ChunksRewritten int
	RowsDropped     int64
}

// RunRetentionWithPolicy deletes or rewrites chunks according to the
// per-partition policy on every interval. fallback is used when the policy has
// no value. It is disabled unless interval is positive and either retention
// source is configured.
// retentionReadiness is implemented by policy resolvers that can tell the
// retention loop whether the first policy load has produced usable values.
type retentionReadiness interface {
	Ready() bool
}

func (e *LogEngine) RunRetentionWithPolicy(ctx context.Context, interval time.Duration, policy RetentionPolicy, fallback time.Duration) {
	if interval <= 0 {
		return
	}
	if policy == nil && fallback <= 0 {
		return
	}
	go func() {
		// Give the access-policy loader a moment to complete its first fetch,
		// then retry a few times if the policy has not produced retention
		// values yet. Without this, a slow first fetch delays the first pass
		// until the next hourly tick.
		for attempt := 0; attempt < 8; attempt++ {
			timer := time.NewTimer(15 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			e.runRetentionOnceWithPolicy(ctx, time.Now().UTC(), policy, fallback)
			ready := true
			if checker, ok := policy.(retentionReadiness); ok {
				ready = checker.Ready()
			}
			if ready || fallback > 0 {
				break
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.runRetentionOnceWithPolicy(ctx, time.Now().UTC(), policy, fallback)
			}
		}
	}()
}

func (e *LogEngine) runRetentionOnceWithPolicy(ctx context.Context, now time.Time, policy RetentionPolicy, fallback time.Duration) {
	for _, signal := range []Signal{SignalLogs, SignalMetrics, SignalTraces} {
		minRetention, ok := minRetentionFor(policy, fallback, signal)
		if !ok || minRetention <= 0 {
			continue
		}
		cutoff := now.Add(-minRetention)
		result, err := e.applyRetentionPolicy(ctx, signal, now, cutoff, policy, fallback)
		if err != nil {
			log.Printf("logengine policy retention failed signal=%s cutoff=%s: %v", signal, cutoff.Format(time.RFC3339), err)
			continue
		}
		if e.compactor != nil {
			e.compactor.recordRetentionPass(result)
		}
		if result.ChunksDeleted > 0 || result.ChunksRewritten > 0 {
			log.Printf("logengine policy retention signal=%s deleted=%d rewritten=%d rows_dropped=%d cutoff=%s",
				signal, result.ChunksDeleted, result.ChunksRewritten, result.RowsDropped, cutoff.Format(time.RFC3339))
		}
	}
}

func (e *LogEngine) applyRetentionPolicy(ctx context.Context, signal Signal, now, listCutoff time.Time, policy RetentionPolicy, fallback time.Duration) (RetentionResult, error) {
	var result RetentionResult
	paths, err := e.store.ListChunkPaths(ctx, signal, time.Time{}, time.Time{})
	if err != nil {
		return result, err
	}
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		manifest, err := e.store.ReadManifest(ctx, signal, path)
		if err != nil {
			if errors.Is(err, ErrGhostChunk) {
				continue
			}
			return result, err
		}
		if !manifest.MinTime.Before(listCutoff) {
			continue
		}
		allExpired, mayHaveExpired := retentionChunkState(manifest, now, policy, fallback, signal)
		if allExpired {
			if err := e.store.Delete(ctx, chunkStoragePath(signal, path)); err != nil {
				return result, err
			}
			result.ChunksDeleted++
			continue
		}
		if !mayHaveExpired {
			continue
		}
		rewrite, err := e.rewriteChunkForRetention(ctx, signal, path, manifest, now, policy, fallback)
		if err != nil {
			return result, err
		}
		result.RowsDropped += rewrite.RowsDropped
		if rewrite.Deleted {
			result.ChunksDeleted++
		}
		if rewrite.Rewritten {
			result.ChunksRewritten++
		}
	}
	return result, nil
}

// retentionChunkState reports whether every record is expired, and whether any
// record could be expired. The second value avoids scanning chunks that are
// entirely inside their retention window.
func retentionChunkState(manifest ChunkManifest, now time.Time, policy RetentionPolicy, fallback time.Duration, signal Signal) (allExpired, mayHaveExpired bool) {
	partitions := manifest.Partitions
	if len(partitions) == 0 {
		partitions = []string{""}
	}
	allExpired = true
	for _, partition := range partitions {
		retention, ok := retentionFor(policy, fallback, partition, signal)
		if !ok || retention <= 0 {
			allExpired = false
			continue
		}
		cutoff := now.Add(-retention)
		if !manifest.MaxTime.Before(cutoff) {
			allExpired = false
		}
		if manifest.MinTime.Before(cutoff) {
			mayHaveExpired = true
		}
	}
	return allExpired, mayHaveExpired
}

type retentionRewrite struct {
	RowsDropped int64
	Rewritten   bool
	Deleted     bool
}

// rewriteChunkForRetention drops expired records and writes the survivors as
// new partition-pure chunks. The source is deleted only after a durable
// compaction marker records the outputs.
func (e *LogEngine) rewriteChunkForRetention(ctx context.Context, signal Signal, path string, manifest ChunkManifest, now time.Time, policy RetentionPolicy, fallback time.Duration) (retentionRewrite, error) {
	dataPath := filepath.Join("chunks", string(signal), path, chunkDataFileName)
	observer := beginQueryPathObservation(signal)
	defer observer.finish()

	// Serialize with normal compaction: the source must not disappear while we
	// scan it and write replacement chunks.
	e.compactor.mu.Lock()
	defer e.compactor.mu.Unlock()
	e.compactor.compactionLevel = 1
	e.compactor.compactionGroup = fmt.Sprintf("retention-%d", time.Now().UTC().UnixNano())

	drop := func(partition string, timestamp time.Time) bool {
		retention, ok := retentionFor(policy, fallback, partition, signal)
		if !ok || retention <= 0 {
			return false
		}
		return timestamp.Before(now.Add(-retention))
	}

	var dropped int64
	var outputs []string
	sources := []string{path}
	seq := 0

	switch signal {
	case SignalLogs:
		survivors := make([]LogRecord, 0, manifest.RecordCount)
		if err := e.query.scanLogParquet(ctx, dataPath, nil, compiledLogQuery{}, time.Time{}, time.Time{}, observer, func(record LogRecord) error {
			if drop(recordPartition(record.Labels), record.Timestamp) {
				dropped++
				return nil
			}
			survivors = append(survivors, record)
			return nil
		}); err != nil {
			return retentionRewrite{}, err
		}
		if dropped == 0 {
			return retentionRewrite{}, nil
		}
		if len(survivors) == 0 {
			if err := e.store.Delete(ctx, chunkStoragePath(signal, path)); err != nil {
				return retentionRewrite{}, err
			}
			return retentionRewrite{RowsDropped: dropped, Deleted: true}, nil
		}
		var err error
		outputs, err = e.compactor.writeLogCompacted(ctx, survivors, 0, &seq, sources)
		if err != nil {
			return retentionRewrite{}, err
		}
	case SignalMetrics:
		survivors := make([]MetricRecord, 0, manifest.RecordCount)
		if err := e.query.scanMetricParquet(ctx, dataPath, MetricQuery{}, nil, time.Time{}, time.Time{}, observer, func(record MetricRecord) error {
			if drop(recordPartition(record.Labels), record.Timestamp) {
				dropped++
				return nil
			}
			survivors = append(survivors, record)
			return nil
		}); err != nil {
			return retentionRewrite{}, err
		}
		if dropped == 0 {
			return retentionRewrite{}, nil
		}
		if len(survivors) == 0 {
			if err := e.store.Delete(ctx, chunkStoragePath(signal, path)); err != nil {
				return retentionRewrite{}, err
			}
			return retentionRewrite{RowsDropped: dropped, Deleted: true}, nil
		}
		var err error
		outputs, err = e.compactor.writeMetricCompacted(ctx, survivors, 0, &seq, sources)
		if err != nil {
			return retentionRewrite{}, err
		}
	case SignalTraces:
		survivors := make([]SpanRecord, 0, manifest.RecordCount)
		if err := e.query.scanTraceParquet(ctx, dataPath, "", "", time.Time{}, time.Time{}, observer, func(record SpanRecord) error {
			if drop(recordPartition(record.Attributes), record.Timestamp) {
				dropped++
				return nil
			}
			survivors = append(survivors, record)
			return nil
		}); err != nil {
			return retentionRewrite{}, err
		}
		if dropped == 0 {
			return retentionRewrite{}, nil
		}
		if len(survivors) == 0 {
			if err := e.store.Delete(ctx, chunkStoragePath(signal, path)); err != nil {
				return retentionRewrite{}, err
			}
			return retentionRewrite{RowsDropped: dropped, Deleted: true}, nil
		}
		var err error
		outputs, err = e.compactor.writeSpanCompacted(ctx, survivors, 0, &seq, sources)
		if err != nil {
			return retentionRewrite{}, err
		}
	default:
		return retentionRewrite{}, fmt.Errorf("unknown signal %s", signal)
	}

	if len(outputs) == 0 {
		return retentionRewrite{}, fmt.Errorf("retention rewrite produced no outputs for %s", path)
	}
	marker := compactionRunMarker{
		Signal:    signal,
		Group:     e.compactor.compactionGroup,
		From:      manifest.MinTime,
		To:        manifest.MaxTime,
		Sources:   sources,
		Outputs:   outputs,
		CreatedAt: time.Now().UTC(),
	}
	if err := e.compactor.writeCompactionMarker(ctx, signal, marker); err != nil {
		return retentionRewrite{}, err
	}
	if err := e.store.Delete(ctx, chunkStoragePath(signal, path)); err != nil {
		return retentionRewrite{}, err
	}
	return retentionRewrite{RowsDropped: dropped, Rewritten: true}, nil
}

func retentionFor(policy RetentionPolicy, fallback time.Duration, partition string, signal Signal) (time.Duration, bool) {
	if policy != nil {
		if retention, ok := policy.Retention(partition, signal); ok && retention > 0 {
			return retention, true
		}
	}
	if fallback > 0 {
		return fallback, true
	}
	return 0, false
}

func minRetentionFor(policy RetentionPolicy, fallback time.Duration, signal Signal) (time.Duration, bool) {
	if policy != nil {
		if retention, ok := policy.MinRetention(signal); ok && retention > 0 {
			if fallback > 0 && fallback < retention {
				return fallback, true
			}
			return retention, true
		}
	}
	if fallback > 0 {
		return fallback, true
	}
	return 0, false
}
