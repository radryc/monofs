package pipeline

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

func testRunStoreConfig(t *testing.T) *PipelineConfig {
	t.Helper()
	cfg, err := ParseConfig([]byte(`
name: run-store
on:
  push:
    branches: [main]
jobs:
  build:
    runs-on: builder
    steps:
      - run: make build
`))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	return cfg
}

func TestKVRunStoreRoundTrip(t *testing.T) {
	store := NewKVRunStore(newMockKVS())
	run := &PipelineRun{
		RunID:        "run-1",
		PipelineName: "run-store",
		State:        RunSucceeded,
		CreatedAt:    time.Now().UTC(),
		Jobs:         map[string]*JobStatus{"build": {JobName: "build", State: JobSucceeded}},
	}
	if err := store.SaveRun(run); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := store.LoadRun("run-store", "run-1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.RunID != run.RunID || loaded.Jobs["build"].State != JobSucceeded {
		t.Fatalf("loaded = %+v", loaded)
	}
	runs, err := store.ListRuns("run-store", 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(runs) != 1 || runs[0].RunID != "run-1" {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestOnTaskResultIgnoresNonOwner(t *testing.T) {
	kvs := newMockKVS()
	store := NewKVRunStore(kvs)
	run := &PipelineRun{
		RunID:        "run-owner",
		Owner:        "router-a",
		PipelineName: "run-store",
		State:        RunRunning,
		CreatedAt:    time.Now().UTC(),
		Jobs:         map[string]*JobStatus{"build": {JobName: "build", State: JobPending, MaxRetries: 2}},
	}
	if err := store.SaveRun(run); err != nil {
		t.Fatalf("save: %v", err)
	}

	orch := NewOrchestrator(NewTaskQueue(kvs), slog.New(slog.DiscardHandler))
	orch.SetRunStore(store)
	orch.SetOwner("router-b")
	orch.RegisterPipeline(testRunStoreConfig(t))

	orch.OnTaskResult(context.Background(), &TaskResult{
		RunID: "run-owner", JobName: "build", State: JobSucceeded, TaskID: "t1",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	})
	loaded, err := store.LoadRun("run-store", "run-owner")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Jobs["build"].State != JobPending {
		t.Fatalf("non-owner advanced the run: %+v", loaded.Jobs["build"])
	}
}

func TestOnTaskResultAdvancesOwnerFromSnapshot(t *testing.T) {
	kvs := newMockKVS()
	store := NewKVRunStore(kvs)
	run := &PipelineRun{
		RunID:        "run-advance",
		Owner:        "router-a",
		PipelineName: "run-store",
		State:        RunRunning,
		CreatedAt:    time.Now().UTC(),
		Jobs:         map[string]*JobStatus{"build": {JobName: "build", State: JobPending, MaxRetries: 2}},
	}
	if err := store.SaveRun(run); err != nil {
		t.Fatalf("save: %v", err)
	}

	orch := NewOrchestrator(NewTaskQueue(kvs), slog.New(slog.DiscardHandler))
	orch.SetRunStore(store)
	orch.SetOwner("router-a")
	orch.RegisterPipeline(testRunStoreConfig(t))

	if found, findErr := store.FindRun("run-advance"); findErr != nil || found == nil {
		t.Fatalf("find before: %v %v", found, findErr)
	}
	orch.OnTaskResult(context.Background(), &TaskResult{
		RunID: "run-advance", JobName: "build", State: JobSucceeded, TaskID: "t1",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	})
	loaded, err := store.LoadRun("run-store", "run-advance")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Jobs["build"].State != JobSucceeded || loaded.State != RunSucceeded {
		t.Fatalf("owner did not advance the run: job=%+v state=%s", loaded.Jobs["build"], loaded.State)
	}
}
