package logengine

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// DiscoveredService is one service present in the requested chunk manifests.
// It is intentionally derived from manifests only: no sample/record scan is
// performed, so the catalog cost is proportional to the number of chunks.
type DiscoveredService struct {
	Service         string
	Partitions      []string
	Signals         []string
	AssetType       string
	IdentityKind    string
	LogCount        int
	ErrorCount      int
	TraceCount      int
	TraceErrorCount int
	MetricSeries    int
	FirstSeen       time.Time
	LastSeen        time.Time
}

// DiscoverServices returns the service catalog for the selected signals and
// time range using chunk manifest service dictionaries. Signals may be empty
// to include logs, metrics, and traces. The bool result is true when every
// chunk in the window carried the current discovery schema; false means the
// catalog is partial and old chunks were skipped.
func (q *QueryEngine) DiscoverServices(ctx context.Context, tenant string, from, to time.Time, signals []Signal) ([]DiscoveredService, bool, error) {
	if len(signals) == 0 {
		signals = []Signal{SignalLogs, SignalMetrics, SignalTraces}
	}
	scope, _ := QueryScopeFromContext(ctx)
	merged := make(map[string]*DiscoveredService)
	partial := false
	add := func(manifest ChunkManifest, signal Signal, service string) {
		if service == "" {
			return
		}
		entry := merged[service]
		if entry == nil {
			entry = &DiscoveredService{Service: service}
			merged[service] = entry
		}
		entry.addSignal(string(signal))
		entry.addPartitions(manifest.ServicePartitions[service])
		if assetType := manifest.ServiceAssetTypes[service]; assetType != "" {
			entry.AssetType = assetType
			entry.IdentityKind = "managed"
		}
		stats := manifest.ServiceStats[service]
		entry.LogCount += stats.LogCount
		entry.ErrorCount += stats.ErrorCount
		entry.TraceCount += stats.TraceCount
		entry.TraceErrorCount += stats.TraceErrorCount
		entry.MetricSeries += stats.MetricSeries
		entry.mergeTime(manifest.MinTime, manifest.MaxTime)
	}

	for _, signal := range signals {
		chunkIDs, err := q.store.ListChunkPaths(ctx, signal, from, to)
		if err != nil {
			return nil, partial, fmt.Errorf("failed to list %s chunks: %w", signal, err)
		}
		remaining := make([]string, 0, len(chunkIDs))
		for _, chunkID := range chunkIDs {
			if minT, maxT, ok := ParseChunkTimeRangeFromID(chunkID); ok {
				if !to.IsZero() && minT.After(to) {
					continue
				}
				if !from.IsZero() && maxT.Before(from) {
					continue
				}
			}
			remaining = append(remaining, chunkID)
		}
		if err := q.checkChunkBudget(len(remaining)); err != nil {
			return nil, partial, err
		}
		q.prefetchManifests(ctx, signal, remaining)
		for _, chunkID := range remaining {
			manifest, err := q.store.ReadManifest(ctx, signal, chunkID)
			if err != nil {
				if err == ErrGhostChunk {
					continue
				}
				return nil, partial, err
			}
			if !to.IsZero() && manifest.MinTime.After(to) {
				continue
			}
			if !from.IsZero() && manifest.MaxTime.Before(from) {
				continue
			}
			if !manifestMatchesScope(manifest, scope) {
				continue
			}
			if manifest.DiscoverySchemaVersion != DiscoverySchemaVersion {
				partial = true
				continue
			}
			if tenant != "" && manifest.Tenant != tenant {
				// A mixed-tenant chunk cannot be attributed safely.
				if manifest.Tenant == "" {
					partial = true
				}
				continue
			}
			for _, service := range manifest.Services {
				add(manifest, signal, service)
			}
		}
	}

	out := make([]DiscoveredService, 0, len(merged))
	for _, entry := range merged {
		sort.Strings(entry.Partitions)
		sort.Strings(entry.Signals)
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, !partial, nil
}

func (s *DiscoveredService) addSignal(signal string) {
	if signal == "" {
		return
	}
	for _, existing := range s.Signals {
		if existing == signal {
			return
		}
	}
	s.Signals = append(s.Signals, signal)
}

func (s *DiscoveredService) addPartitions(partitions []string) {
	for _, partition := range partitions {
		if partition == "" {
			continue
		}
		found := false
		for _, existing := range s.Partitions {
			if existing == partition {
				found = true
				break
			}
		}
		if !found {
			s.Partitions = append(s.Partitions, partition)
		}
	}
}

func (s *DiscoveredService) mergeTime(minT, maxT time.Time) {
	if !minT.IsZero() && (s.FirstSeen.IsZero() || minT.Before(s.FirstSeen)) {
		s.FirstSeen = minT
	}
	if !maxT.IsZero() && maxT.After(s.LastSeen) {
		s.LastSeen = maxT
	}
}
