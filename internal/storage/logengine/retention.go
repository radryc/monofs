package logengine

import (
	"context"
	"errors"
	"log"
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

// RunRetentionWithPolicy deletes chunks older than the per-partition policy on
// every interval. fallback is used when the policy has no value. It is disabled
// unless interval is positive and either retention source is configured.
func (e *LogEngine) RunRetentionWithPolicy(ctx context.Context, interval time.Duration, policy RetentionPolicy, fallback time.Duration) {
	if interval <= 0 {
		return
	}
	if policy == nil && fallback <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		e.runRetentionOnceWithPolicy(ctx, time.Now().UTC(), policy, fallback)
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
		deleted, err := e.deleteExpiredChunks(ctx, signal, now, cutoff, policy, fallback)
		if err != nil {
			log.Printf("logengine policy retention failed signal=%s cutoff=%s: %v", signal, cutoff.Format(time.RFC3339), err)
			continue
		}
		if deleted > 0 {
			log.Printf("logengine policy retention deleted signal=%s chunks=%d cutoff=%s", signal, deleted, cutoff.Format(time.RFC3339))
		}
	}
}

// deleteExpiredChunks removes a chunk only when every partition it contains is
// past its own retention cutoff. Mixed chunks with at least one retained
// partition are left for the rewrite phase.
func (e *LogEngine) deleteExpiredChunks(ctx context.Context, signal Signal, now, listCutoff time.Time, policy RetentionPolicy, fallback time.Duration) (int, error) {
	paths, err := e.store.ListChunkPaths(ctx, signal, time.Time{}, listCutoff)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		manifest, err := e.store.ReadManifest(ctx, signal, path)
		if err != nil {
			if errors.Is(err, ErrGhostChunk) {
				continue
			}
			return deleted, err
		}
		if !manifest.MaxTime.Before(listCutoff) {
			continue
		}
		partitions := manifest.Partitions
		if len(partitions) == 0 {
			partitions = []string{""}
		}
		allExpired := true
		for _, partition := range partitions {
			retention, ok := retentionFor(policy, fallback, partition, signal)
			if !ok || retention <= 0 {
				allExpired = false
				break
			}
			if !manifest.MaxTime.Before(now.Add(-retention)) {
				allExpired = false
				break
			}
		}
		if !allExpired {
			continue
		}
		if err := e.store.Delete(ctx, chunkStoragePath(signal, path)); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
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
