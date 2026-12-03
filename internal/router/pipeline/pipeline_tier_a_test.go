package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTierA_Itoa(t *testing.T) {
	cases := map[int]string{0: "0", 1: "1", 9: "9", 10: "10", 1234: "1234"}
	for n, want := range cases {
		if got := itoa(n); got != want {
			t.Errorf("itoa(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestTierA_ComputeChangedFilesFromGit(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	runGit(t, "init", "-q")
	runGit(t, "config", "user.email", "t@example.com")
	runGit(t, "config", "user.name", "t")

	writeFileForTest(t, "a.txt", "one")
	runGit(t, "add", ".")
	runGit(t, "commit", "-q", "-m", "one")

	writeFileForTest(t, "b.txt", "two")
	runGit(t, "add", ".")
	runGit(t, "commit", "-q", "-m", "two")

	files, err := ComputeChangedFilesFromHead(1)
	if err != nil {
		t.Fatalf("ComputeChangedFilesFromHead: %v", err)
	}
	if len(files) != 1 || files[0] != "b.txt" {
		t.Fatalf("files = %v, want [b.txt]", files)
	}

	files, err = ComputeChangedFiles("HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("ComputeChangedFiles: %v", err)
	}
	if len(files) != 1 || files[0] != "b.txt" {
		t.Fatalf("files = %v, want [b.txt]", files)
	}

	// A diff with no changes returns nil.
	files, err = ComputeChangedFiles("HEAD", "HEAD")
	if err != nil || files != nil {
		t.Fatalf("empty diff = %v, %v", files, err)
	}
}

func TestTierA_ComputeChangedFilesFromHeadError(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, err := ComputeChangedFilesFromHead(1); err == nil {
		t.Fatal("diff outside a git repository should fail")
	}
	if _, err := ComputeChangedFiles("HEAD~1", "HEAD"); err == nil {
		t.Fatal("diff outside a git repository should fail")
	}
}

type faultyKVS struct {
	*mockKVS
	listErr   error
	writeErr  error
	readErr   error
	deleteErr error
	writeErrs map[string]error
}

func newFaultyKVS() *faultyKVS {
	return &faultyKVS{mockKVS: newMockKVS()}
}

func (f *faultyKVS) Write(path string, content []byte, expected string) (string, error) {
	if err, ok := f.writeErrs[path]; ok {
		return "", err
	}
	if f.writeErr != nil {
		return "", f.writeErr
	}
	return f.mockKVS.Write(path, content, expected)
}

func (f *faultyKVS) Read(path string) ([]byte, string, error) {
	if f.readErr != nil {
		return nil, "", f.readErr
	}
	return f.mockKVS.Read(path)
}

func (f *faultyKVS) List(dir string) ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.mockKVS.List(dir)
}

func (f *faultyKVS) Delete(path string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.mockKVS.Delete(path)
}

func TestTierA_TaskQueueEnqueueTasksAndResults(t *testing.T) {
	q := NewTaskQueue(newMockKVS())
	tasks := []*Task{
		{JobName: "a", Steps: []StepConfig{{Run: "true"}}},
		{JobName: "b", Steps: []StepConfig{{Run: "true"}}},
	}
	if err := q.EnqueueTasks("run-1", tasks); err != nil {
		t.Fatalf("EnqueueTasks: %v", err)
	}
	if tasks[0].TaskID == "" || tasks[0].MaxRetries != 2 || tasks[0].TimeoutSec != 600 {
		t.Fatalf("task defaults not applied: %+v", tasks[0])
	}

	listed, err := q.ListRunTasks("run-1")
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListRunTasks = %d, %v", len(listed), err)
	}

	for _, task := range tasks {
		if err := q.WriteResult("run-1", &TaskResult{TaskID: task.TaskID, RunID: "run-1", JobName: task.JobName}); err != nil {
			t.Fatalf("WriteResult: %v", err)
		}
	}
	results, err := q.ListRunResults("run-1")
	if err != nil || len(results) != 2 {
		t.Fatalf("ListRunResults = %d, %v", len(results), err)
	}

	// Missing tasks and results surface errors.
	if _, err := q.GetTask("run-1", "missing"); err == nil {
		t.Fatal("GetTask(missing) should fail")
	}
	if _, err := q.GetResult("run-1", "missing"); err == nil {
		t.Fatal("GetResult(missing) should fail")
	}

	// Corrupt entries are skipped by the list helpers.
	bad := newMockKVS()
	q2 := NewTaskQueue(bad)
	_ = q2.EnqueueTask("run-2", &Task{JobName: "a"})
	tasksDir := q2.tasksDir("run-2")
	_, _ = bad.Write(tasksDir+"/corrupt.json", []byte("not json"), "")
	if _, err := q2.GetTask("run-2", "corrupt"); err == nil {
		t.Fatal("GetTask on corrupt JSON should fail")
	}
	if got, err := q2.ListRunTasks("run-2"); err != nil || len(got) != 1 {
		t.Fatalf("ListRunTasks should skip corrupt entries: %d, %v", len(got), err)
	}
	_, _ = bad.Write(q2.resultsDir("run-2")+"/corrupt.json", []byte("not json"), "")
	if _, err := q2.GetResult("run-2", "corrupt"); err == nil {
		t.Fatal("GetResult on corrupt JSON should fail")
	}
	if got, err := q2.ListRunResults("run-2"); err != nil || len(got) != 0 {
		t.Fatalf("ListRunResults should skip corrupt entries: %d, %v", len(got), err)
	}
}

func TestTierA_TaskQueueErrorPaths(t *testing.T) {
	f := newFaultyKVS()
	q := NewTaskQueue(f)

	f.listErr = errors.New("list down")
	if _, err := q.ClaimTask("run", "worker"); err == nil {
		t.Fatal("ClaimTask list error should surface")
	}
	if _, err := q.ListRunTasks("run"); err == nil {
		t.Fatal("ListRunTasks list error should surface")
	}
	if _, err := q.ListRunResults("run"); err == nil {
		t.Fatal("ListRunResults list error should surface")
	}
	f.listErr = nil

	f.writeErr = errors.New("write down")
	if err := q.EnqueueTask("run", &Task{}); err == nil {
		t.Fatal("EnqueueTask write error should surface")
	}
	if err := q.EnqueueTasks("run", []*Task{{}}); err == nil {
		t.Fatal("EnqueueTasks should surface errors")
	}
	if err := q.WriteResult("run", &TaskResult{TaskID: "t"}); err == nil {
		t.Fatal("WriteResult write error should surface")
	}
	f.writeErr = nil

	f.readErr = errors.New("read down")
	if _, err := q.GetTask("run", "t"); err == nil {
		t.Fatal("GetTask read error should surface")
	}
	if _, err := q.GetResult("run", "t"); err == nil {
		t.Fatal("GetResult read error should surface")
	}
	f.readErr = nil

	// The task directory contains a hidden file and a live file whose claim
	// write fails with a retryable conflict.
	tasksDir := q.tasksDir("run")
	_, _ = f.mockKVS.Write(tasksDir+"/.hidden.json", []byte("{}"), "")
	_, _ = f.mockKVS.Write(tasksDir+"/live.json", []byte(`{"task_id":"live"}`), "")
	f.writeErrs = map[string]error{q.claimPath("run", "live"): errors.New("already exists")}
	if task, err := q.ClaimTask("run", "worker"); err != nil || task != nil {
		t.Fatalf("claim conflict should be retried: %+v, %v", task, err)
	}

	// A non-retryable claim error is returned.
	f.writeErrs = map[string]error{q.claimPath("run", "live"): errors.New("disk full")}
	if _, err := q.ClaimTask("run", "worker"); err == nil {
		t.Fatal("non-retryable claim error should surface")
	}
	f.writeErrs = nil

	// A corrupt task payload after claiming deletes the claim and fails.
	_, _ = f.mockKVS.Write(tasksDir+"/live.json", []byte("not json"), "")
	if _, err := q.ClaimTask("run", "worker"); err == nil {
		t.Fatal("corrupt task should fail the claim")
	}
	if _, _, err := f.mockKVS.Read(q.claimPath("run", "live")); err == nil {
		t.Fatal("claim should have been rolled back")
	}

	// Already-claimed tasks are skipped.
	_, _ = f.mockKVS.Write(tasksDir+"/live.json", []byte(`{"task_id":"live"}`), "")
	_, _ = f.mockKVS.Write(q.claimPath("run", "live"), []byte("{}"), "")
	if task, err := q.ClaimTask("run", "worker"); err != nil || task != nil {
		t.Fatalf("claimed task should be skipped: %+v, %v", task, err)
	}

	// Finished tasks are skipped.
	_ = f.mockKVS.Delete(q.claimPath("run", "live"))
	_, _ = f.mockKVS.Write(q.resultPath("run", "live"), []byte("{}"), "")
	if task, err := q.ClaimTask("run", "worker"); err != nil || task != nil {
		t.Fatalf("finished task should be skipped: %+v, %v", task, err)
	}
}

func TestTierA_TaskQueueClaimSuccess(t *testing.T) {
	q := NewTaskQueue(newMockKVS())
	task := &Task{JobName: "a", Steps: []StepConfig{{Run: "true"}}}
	if err := q.EnqueueTask("run-3", task); err != nil {
		t.Fatal(err)
	}
	if err := q.WriteResult("run-3", &TaskResult{TaskID: "other"}); err != nil {
		t.Fatal(err)
	}
	claimed, err := q.ClaimTask("run-3", "worker-1")
	if err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if claimed == nil || claimed.TaskID != task.TaskID {
		t.Fatalf("ClaimTask = %+v", claimed)
	}
	if _, err := q.ClaimTask("run-3", "worker-2"); err != nil {
		t.Fatalf("second claim: %v", err)
	}
}

func TestTierA_CleanupRunToleratesListErrors(t *testing.T) {
	f := newFaultyKVS()
	q := NewTaskQueue(f)
	f.listErr = errors.New("list down")
	if err := q.CleanupRun("run"); err != nil {
		t.Fatalf("CleanupRun should ignore list errors: %v", err)
	}
	// Entries returned as bare names are joined with the directory.
	_, _ = f.mockKVS.Write(q.tasksDir("run2")+"/t.json", []byte("{}"), "")
	f.listErr = nil
	if err := q.CleanupRun("run2"); err != nil {
		t.Fatalf("CleanupRun: %v", err)
	}
	if entries, _ := f.mockKVS.List(q.tasksDir("run2")); len(entries) != 0 {
		t.Fatalf("tasks not cleaned: %v", entries)
	}
}

func TestTierA_MatrixVarJSON(t *testing.T) {
	expr := MatrixVar{Expr: "${{ needs.x.outputs.y }}"}
	data, err := expr.MarshalJSON()
	if err != nil || string(data) != `"${{ needs.x.outputs.y }}"` {
		t.Fatalf("expr MarshalJSON = %s, %v", data, err)
	}
	static := MatrixVar{Static: []string{"a", "b"}}
	data, err = static.MarshalJSON()
	if err != nil || string(data) != `["a","b"]` {
		t.Fatalf("static MarshalJSON = %s, %v", data, err)
	}
}

func TestTierA_ConfigValidation(t *testing.T) {
	cases := []string{
		"jobs:\n  a:\n    runs-on: builder\n    steps:\n      - run: x\n",
		"name: p\n",
		"name: p\njobs:\n  a:\n    steps:\n      - run: x\n",
		"name: p\njobs:\n  a:\n    runs-on: bogus\n    steps:\n      - run: x\n",
		"name: p\njobs:\n  a:\n    runs-on: builder\n",
		"name: p\njobs:\n  a:\n    runs-on: builder\n    needs: [missing]\n    steps:\n      - run: x\n",
		"name: p\njobs:\n  a:\n    runs-on: builder\n    needs: [b]\n    steps:\n      - run: x\n  b:\n    runs-on: builder\n    needs: [a]\n    steps:\n      - run: x\n",
	}
	for i, data := range cases {
		if _, err := ParseConfig([]byte(data)); err == nil {
			t.Fatalf("case %d should fail validation", i)
		}
	}
	if _, err := ParsePackageMeta([]byte("packages: [")); err == nil {
		t.Fatal("invalid package metadata should fail")
	}
	if _, err := LoadPackageMeta(context.Background(), "/definitely/missing.yaml"); err == nil {
		t.Fatal("missing package metadata should fail")
	}
}

func TestTierA_OrchestratorAccessors(t *testing.T) {
	orch := testOrchestrator()
	configs := orch.PipelineConfigs()
	if len(configs) != 1 || configs["test-pipeline"] == nil {
		t.Fatalf("PipelineConfigs = %v", configs)
	}
	// The returned map must not alias the orchestrator's.
	delete(configs, "test-pipeline")
	if len(orch.PipelineConfigs()) != 1 {
		t.Fatal("PipelineConfigs returned an aliasing map")
	}

	if orch.hasActiveJobs(&PipelineRun{Jobs: map[string]*JobStatus{"a": {State: JobRunning}}}) != true {
		t.Fatal("hasActiveJobs should see a running job")
	}
	if orch.hasActiveJobs(&PipelineRun{Jobs: map[string]*JobStatus{"a": {State: JobSucceeded}}}) {
		t.Fatal("hasActiveJobs should not see a finished job")
	}
	if !orch.anyJobFailed(&PipelineRun{Jobs: map[string]*JobStatus{"a": {State: JobFailed}}}) {
		t.Fatal("anyJobFailed should see a failed job")
	}
	if orch.anyJobFailed(&PipelineRun{Jobs: map[string]*JobStatus{"a": {State: JobSucceeded}}}) {
		t.Fatal("anyJobFailed should be false")
	}

	orch.maxHistory = 1
	orch.addToHistory(&PipelineRun{RunID: "1"})
	orch.addToHistory(&PipelineRun{RunID: "2"})
	if len(orch.runHistory) != 1 || orch.runHistory[0].RunID != "2" {
		t.Fatalf("history = %+v", orch.runHistory)
	}
}

func TestTierA_OrchestratorInternalBranches(t *testing.T) {
	orch := testOrchestrator()
	cfg := orch.configs["test-pipeline"]

	// rememberTaskLocked ignores nil and task IDs that were not assigned.
	orch.rememberTaskLocked(nil)
	orch.rememberTaskLocked(&Task{})
	if len(orch.tasks) != 0 {
		t.Fatalf("tasks = %v", orch.tasks)
	}

	// retryTaskLocked returns nil when neither the original task nor the
	// pipeline config can supply one.
	run := &PipelineRun{RunID: "r", PipelineName: "missing", Jobs: map[string]*JobStatus{}}
	if got := orch.retryTaskLocked(run, "job", "task", 1); got != nil {
		t.Fatalf("retryTaskLocked = %+v", got)
	}
	// It falls back to the job config when the original task is unknown.
	run2 := &PipelineRun{RunID: "r2", PipelineName: cfg.Name, Jobs: map[string]*JobStatus{}}
	retry := orch.retryTaskLocked(run2, "build", "unknown", 3)
	if retry == nil || retry.MaxRetries != 3 || retry.TimeoutSec != 600 {
		t.Fatalf("fallback retry = %+v", retry)
	}

	// canRunJob rejects unknown jobs and failing conditions.
	if orch.canRunJob(cfg, run2, "missing", WebhookEvent{}, nil) {
		t.Fatal("unknown job should not run")
	}
	cfgWithIf := &PipelineConfig{Jobs: map[string]JobConfig{"j": {If: "failure()"}}}
	if orch.canRunJob(cfgWithIf, &PipelineRun{State: RunRunning}, "j", WebhookEvent{}, nil) {
		t.Fatal("failure() condition should not run a running pipeline")
	}
	if !orch.canRunJob(cfgWithIf, &PipelineRun{State: RunFailed}, "j", WebhookEvent{}, nil) {
		t.Fatal("failure() condition should run a failed pipeline")
	}

	// enqueueJobTasks returns zero for an unknown job.
	if got := orch.enqueueJobTasks(run2, cfg, "missing", nil); got != 0 {
		t.Fatalf("enqueueJobTasks(missing) = %d", got)
	}
	// A matrix with an unresolvable expression logs and skips.
	badMatrix := &PipelineConfig{Jobs: map[string]JobConfig{
		"j": {RunsOn: "builder", Steps: []StepConfig{{Run: "x"}}, Strategy: &StrategyConfig{Matrix: MatrixConfig{
			"os": {Expr: "${{ needs.missing.outputs.x }}"},
		}}},
	}}
	run3 := &PipelineRun{RunID: "r3", Jobs: map[string]*JobStatus{}}
	if got := orch.enqueueJobTasks(run3, badMatrix, "j", nil); got != 0 {
		t.Fatalf("unresolvable matrix = %d", got)
	}
}

func TestTierA_ResolveNeedsOutputExpr(t *testing.T) {
	run := &PipelineRun{Jobs: map[string]*JobStatus{
		"a": {Outputs: map[string]string{"pkgs": "x, y ,,"}},
		"b": {Outputs: nil},
	}}
	cases := []struct {
		expr  string
		want  []string
		found bool
	}{
		{"not-an-expr", nil, false},
		{"${{ needs.a.outputs.pkgs", nil, false},
		{"${{ needs.a.pkgs }}", nil, false},
		{"${{ needs..outputs.pkgs }}", nil, false},
		{"${{ needs.a.outputs. }}", nil, false},
		{"${{ needs.a.outputs.pkgs }}", []string{"x", "y"}, true},
		{"${{ needs.zzz.outputs.pkgs }}", nil, true},
		{"${{ needs.b.outputs.pkgs }}", nil, true},
	}
	for _, tc := range cases {
		got, found := resolveNeedsOutputExpr(tc.expr, run)
		if found != tc.found || len(got) != len(tc.want) {
			t.Fatalf("resolveNeedsOutputExpr(%q) = %v, %v", tc.expr, got, found)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("resolveNeedsOutputExpr(%q)[%d] = %q", tc.expr, i, got[i])
			}
		}
	}

	if got := substituteNeedsOutputs("plain command", nil); got != "plain command" {
		t.Fatalf("substituteNeedsOutputs = %q", got)
	}
	resolver := map[string]string{"a.outputs.x": "value"}
	if got := substituteNeedsOutputs("run ${{ needs.a.outputs.x }}", resolver); got != "run value" {
		t.Fatalf("substituteNeedsOutputs = %q", got)
	}
}

func TestTierA_ExecuteRunGuards(t *testing.T) {
	orch := testOrchestrator()
	cfg := orch.configs["test-pipeline"]

	// A run that is not pending is left untouched.
	run := &PipelineRun{RunID: "r", PipelineName: cfg.Name, State: RunRunning, Jobs: map[string]*JobStatus{}}
	orch.executeRun(run, cfg, WebhookEvent{}, nil)
	if run.State != RunRunning {
		t.Fatalf("state = %s", run.State)
	}

	// A run whose job is already in flight keeps running instead of
	// being marked succeeded.
	inflight := &PipelineRun{
		RunID:        "r2",
		PipelineName: cfg.Name,
		State:        RunPending,
		Jobs: map[string]*JobStatus{
			"build":  {State: JobRunning},
			"deploy": {State: JobSucceeded},
		},
	}
	orch.executeRun(inflight, cfg, WebhookEvent{}, nil)
	if inflight.State != RunRunning {
		t.Fatalf("inflight run state = %s", inflight.State)
	}
}

func TestTierA_CancelExistingRuns(t *testing.T) {
	orch := testOrchestrator()
	run := &PipelineRun{RunID: "r", PipelineName: "test-pipeline", State: RunRunning, Jobs: map[string]*JobStatus{}}
	orch.runs["r"] = run
	orch.cancelExistingRuns("test-pipeline", "group")
	if run.State != RunCancelled {
		t.Fatalf("state = %s, want cancelled", run.State)
	}
}

func TestTierA_Percentile(t *testing.T) {
	if got := percentile(nil, 50); got != 0 {
		t.Fatalf("percentile(nil) = %d", got)
	}
	if got := percentile([]int64{5}, 95); got != 5 {
		t.Fatalf("percentile = %d", got)
	}
	if got := percentile([]int64{3, 1, 2}, 100); got != 3 {
		t.Fatalf("percentile(p100) = %d", got)
	}
	_ = time.Now()
}
