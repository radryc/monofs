package pipeline

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// RunHistoryPrefix stores durable run snapshots. It lives under the shared
// /.pipelines/ prefix so every router sees the same history.
const RunHistoryPrefix = "/.pipelines/.runs"

// RunStore persists pipeline runs across routers.
type RunStore interface {
	SaveRun(run *PipelineRun) error
	LoadRun(pipelineName, runID string) (*PipelineRun, error)
	// FindRun locates a run when the caller only knows its ID (cold cache).
	FindRun(runID string) (*PipelineRun, error)
	ListRuns(pipelineName string, limit int) ([]*PipelineRun, error)
}

// KVRunStore stores run snapshots through the same KVS client used by the
// task queue (and therefore the shared Guardian version backend).
type KVRunStore struct {
	kvs  KVSClient
	mu   sync.Mutex
	last map[string]int64
}

// NewKVRunStore builds a run store backed by the pipeline KVS.
func NewKVRunStore(kvs KVSClient) *KVRunStore {
	return &KVRunStore{kvs: kvs, last: make(map[string]int64)}
}

// sanitizePipelineName keeps the per-pipeline directory a single path
// segment. The original name is still stored inside the snapshot.
func sanitizePipelineName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "_unknown"
	}
	replacer := strings.NewReplacer("/", "_", "\\", "_", " ", "_", ".", "_")
	return replacer.Replace(name)
}

func runPipelineDir(pipelineName string) string {
	return RunHistoryPrefix + "/" + sanitizePipelineName(pipelineName)
}

func runSnapshotPath(pipelineName, runID string) string {
	return runPipelineDir(pipelineName) + "/" + runID + ".json"
}

// parseRunEntry extracts <pipeline>/<run>.json from a listing entry. The KVS
// list returns paths relative to the requested prefix (e.g.
// "run-store/abc.json") or full paths in tests; both are accepted.
func parseRunEntry(entry string) (pipeline, runID string, ok bool) {
	entry = strings.TrimSpace(entry)
	entry = strings.TrimSuffix(entry, "/")
	if !strings.HasSuffix(entry, ".json") {
		return "", "", false
	}
	entry = strings.TrimSuffix(entry, ".json")
	i := strings.LastIndex(entry, "/")
	if i < 0 {
		return "", "", false
	}
	runID = entry[i+1:]
	rest := entry[:i]
	if j := strings.LastIndex(rest, "/"); j >= 0 {
		rest = rest[j+1:]
	}
	if rest == "" || runID == "" {
		return "", "", false
	}
	return rest, runID, true
}

func (s *KVRunStore) SaveRun(run *PipelineRun) error {
	if run == nil || strings.TrimSpace(run.RunID) == "" {
		return nil
	}
	s.mu.Lock()
	if run.Revision > 0 && run.Revision <= s.last[run.RunID] {
		s.mu.Unlock()
		return nil
	}
	if run.Revision > 0 {
		s.last[run.RunID] = run.Revision
	}
	s.mu.Unlock()

	data, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("marshal run: %w", err)
	}
	if _, err := s.kvs.Write(runSnapshotPath(run.PipelineName, run.RunID), data, ""); err != nil {
		return fmt.Errorf("save run %s: %w", run.RunID, err)
	}
	return nil
}

func (s *KVRunStore) LoadRun(pipelineName, runID string) (*PipelineRun, error) {
	data, _, err := s.kvs.Read(runSnapshotPath(pipelineName, runID))
	if err != nil {
		return nil, fmt.Errorf("load run %s: %w", runID, err)
	}
	var run PipelineRun
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("decode run %s: %w", runID, err)
	}
	return &run, nil
}

func (s *KVRunStore) FindRun(runID string) (*PipelineRun, error) {
	entries, err := s.kvs.List(RunHistoryPrefix)
	if err != nil {
		return nil, fmt.Errorf("list run pipelines: %w", err)
	}
	for _, entry := range entries {
		pipeline, entryRunID, ok := parseRunEntry(entry)
		if !ok || entryRunID != runID {
			continue
		}
		run, err := s.LoadRun(pipeline, runID)
		if err == nil && run != nil {
			return run, nil
		}
	}
	return nil, fmt.Errorf("run not found: %s", runID)
}

func (s *KVRunStore) ListRuns(pipelineName string, limit int) ([]*PipelineRun, error) {
	if strings.TrimSpace(pipelineName) != "" {
		return s.listPipelineRuns(pipelineName, limit)
	}
	entries, err := s.kvs.List(RunHistoryPrefix)
	if err != nil {
		return nil, fmt.Errorf("list run pipelines: %w", err)
	}
	runs := make([]*PipelineRun, 0, len(entries))
	for _, entry := range entries {
		pipeline, runID, ok := parseRunEntry(entry)
		if !ok {
			continue
		}
		run, err := s.LoadRun(pipeline, runID)
		if err != nil || run == nil {
			continue
		}
		runs = append(runs, run)
	}
	sortRuns(runs)
	if limit > 0 && len(runs) > limit {
		runs = runs[:limit]
	}
	return runs, nil
}

func (s *KVRunStore) listPipelineRuns(pipelineName string, limit int) ([]*PipelineRun, error) {
	entries, err := s.kvs.List(runPipelineDir(pipelineName))
	if err != nil {
		return nil, err
	}
	runs := make([]*PipelineRun, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSuffix(strings.TrimSpace(entry), "/")
		if !strings.HasSuffix(entry, ".json") {
			continue
		}
		runID := strings.TrimSuffix(entry[strings.LastIndex(entry, "/")+1:], ".json")
		if runID == "" {
			continue
		}
		run, err := s.LoadRun(pipelineName, runID)
		if err != nil {
			continue
		}
		runs = append(runs, run)
		if limit > 0 && len(runs) >= limit {
			break
		}
	}
	sortRuns(runs)
	return runs, nil
}

func sortRuns(runs []*PipelineRun) {
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].CreatedAt.Equal(runs[j].CreatedAt) {
			return runs[i].CreatedAt.After(runs[j].CreatedAt)
		}
		return runs[i].RunID > runs[j].RunID
	})
}
