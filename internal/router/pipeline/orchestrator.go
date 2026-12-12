// Package pipeline runs declarative build-and-test jobs against MonoFS workspaces.
package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type Orchestrator struct {
	mu      sync.RWMutex
	runs    map[string]*PipelineRun
	configs map[string]*PipelineConfig
	queue   *TaskQueue
	logger  *slog.Logger

	// tasks keeps the enqueued task definitions by task ID so a retry can
	// reuse the original steps/runner/matrix expansion instead of sending an
	// empty builder task.
	tasks map[string]*Task

	runHistory []*PipelineRun
	maxHistory int

	// runStore persists snapshots so every router can serve run history.
	runStore RunStore
	// owner identifies this router; only the owner advances a run.
	owner string
	// cachedRuns mirrors the shared run history so UI polls never read the
	// KVS. It is refreshed on run snapshot events and by a timer.
	cachedRuns   map[string]*PipelineRun
	runPipelines map[string]string
	cacheAt      time.Time

	// onRunFinished, when set, is invoked (in its own goroutine) when a
	// run transitions into a terminal state.
	onRunFinished func(run *PipelineRun)
}

// SetRunStore installs durable run persistence.
func (o *Orchestrator) SetRunStore(store RunStore) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.runStore = store
}

// SetOwner sets the router identity that owns runs created here.
func (o *Orchestrator) SetOwner(owner string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.owner = owner
}

// persistRun writes a best-effort snapshot outside the orchestrator lock.
func (o *Orchestrator) persistRun(snapshot *PipelineRun) {
	if snapshot == nil {
		return
	}
	snapshot.Revision = time.Now().UnixNano()
	o.mu.Lock()
	store := o.runStore
	o.cachedRuns[snapshot.RunID] = cloneRun(snapshot)
	o.runPipelines[snapshot.RunID] = snapshot.PipelineName
	o.mu.Unlock()
	if store == nil {
		return
	}
	if err := store.SaveRun(snapshot); err != nil {
		o.logger.Warn("pipeline run snapshot save failed", "run_id", snapshot.RunID, "error", err)
	}
}

// IngestRunSnapshot merges a snapshot observed from another router into the
// cache. Older revisions never overwrite newer ones.
func (o *Orchestrator) IngestRunSnapshot(run *PipelineRun) {
	if run == nil || strings.TrimSpace(run.RunID) == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if existing, ok := o.cachedRuns[run.RunID]; ok && existing.Revision > run.Revision {
		return
	}
	o.cachedRuns[run.RunID] = cloneRun(run)
	o.runPipelines[run.RunID] = run.PipelineName
	// A restarted owner can adopt the snapshot and continue driving the run.
	if run.Owner != "" && (o.owner == "" || run.Owner == o.owner) {
		if _, ok := o.runs[run.RunID]; !ok {
			o.runs[run.RunID] = cloneRun(run)
		}
	}
}

// StartRunHistorySync refreshes the shared run cache on a timer. Live updates
// arrive through run snapshot change events; the timer is a safety net for a
// missed event or a cold start.
func (o *Orchestrator) StartRunHistorySync(stop <-chan struct{}, interval time.Duration) {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	go func() {
		o.refreshRunCache()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				o.refreshRunCache()
			}
		}
	}()
}

func (o *Orchestrator) refreshRunCache() {
	o.mu.RLock()
	store := o.runStore
	o.mu.RUnlock()
	if store == nil {
		return
	}
	runs, err := store.ListRuns("", 200)
	if err != nil {
		if o.logger != nil {
			o.logger.Warn("pipeline run history refresh failed", "error", err)
		}
		return
	}
	for _, run := range runs {
		o.IngestRunSnapshot(run)
	}
	o.mu.Lock()
	o.cacheAt = time.Now()
	o.mu.Unlock()
}

func NewOrchestrator(queue *TaskQueue, logger *slog.Logger) *Orchestrator {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Orchestrator{
		runs:         make(map[string]*PipelineRun),
		configs:      make(map[string]*PipelineConfig),
		tasks:        make(map[string]*Task),
		queue:        queue,
		logger:       logger,
		maxHistory:   100,
		cachedRuns:   make(map[string]*PipelineRun),
		runPipelines: make(map[string]string),
	}
}

// SetOnRunFinished installs a callback invoked when a run finishes.
func (o *Orchestrator) SetOnRunFinished(fn func(run *PipelineRun)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.onRunFinished = fn
}

func (o *Orchestrator) RegisterPipeline(cfg *PipelineConfig) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.configs[cfg.Name] = cfg
}

func (o *Orchestrator) UnregisterPipeline(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.configs, name)
}

func (o *Orchestrator) ListPipelines() []*PipelineConfig {
	o.mu.RLock()
	defer o.mu.RUnlock()
	result := make([]*PipelineConfig, 0, len(o.configs))
	for _, cfg := range o.configs {
		result = append(result, cfg)
	}
	return result
}

func (o *Orchestrator) StartRun(cfg *PipelineConfig, event WebhookEvent, affected []string) (*PipelineRun, error) {
	o.mu.Lock()

	if cfg.Concurrency != nil && cfg.Concurrency.CancelInProgress {
		o.cancelExistingRuns(cfg.Name, cfg.Concurrency.Group)
	}

	run := &PipelineRun{
		RunID:        uuid.New().String(),
		Owner:        o.owner,
		PipelineName: cfg.Name,
		State:        RunPending,
		Trigger:      event.EventType,
		CommitSHA:    event.CommitSHA,
		Branch:       event.Branch,
		Tag:          event.Tag,
		PRNumber:     event.PRNumber,
		RepoFullName: repoFullNameFromURL(event.RepoURL),
		RepoURL:      event.RepoURL,
		ChangedFiles: event.ChangedFiles,
		CreatedAt:    time.Now(),
		Jobs:         make(map[string]*JobStatus),
		Affected:     affected,
	}

	for jobName, jobConfig := range cfg.Jobs {
		run.Jobs[jobName] = &JobStatus{
			JobName:    jobName,
			State:      JobPending,
			MaxRetries: 2,
			Needs:      jobConfig.Needs,
		}
	}

	o.runs[run.RunID] = run
	o.addToHistory(run)

	o.logger.Info("pipeline run started",
		"pipeline", cfg.Name,
		"run_id", run.RunID,
		"trigger", event.EventType,
	)
	snapshot := cloneRun(run)
	o.mu.Unlock()
	o.persistRun(snapshot)

	go o.executeRun(run, cfg, event, affected)

	return run, nil
}

func (o *Orchestrator) cancelExistingRuns(pipelineName, group string) {
	for _, run := range o.runs {
		if run.PipelineName == pipelineName && run.State == RunRunning {
			o.logger.Info("cancelling existing run for concurrency group",
				"run_id", run.RunID,
				"group", group,
			)
			o.cancelRunLocked(run)
		}
	}
}

func (o *Orchestrator) executeRun(run *PipelineRun, cfg *PipelineConfig, event WebhookEvent, affected []string) {
	var notify bool

	o.mu.Lock()

	// Guard: only initialize a freshly-pending run. A run that has already
	// been driven to a terminal state (e.g. by a cancel or a direct task
	// result) must not be reset.
	if run.State != RunPending {
		o.mu.Unlock()
		return
	}

	o.setRunStateLocked(run, RunRunning)
	now := time.Now()
	run.StartedAt = &now

	entrypoints := cfg.EntrypointJobs()
	jobsStarted := 0
	for _, jobName := range entrypoints {
		// A concurrent task result may have already driven this entrypoint to a
		// terminal state before executeRun acquired the lock; do not reset it.
		if j, ok := run.Jobs[jobName]; !ok || j.State != JobPending {
			continue
		}
		if o.canRunJob(cfg, run, jobName, event, affected) {
			enqueued := o.enqueueJobTasks(run, cfg, jobName, affected)
			if enqueued > 0 {
				o.setJobStateLocked(run, jobName, JobRunning)
				jobsStarted++
			} else {
				o.setJobStateLocked(run, jobName, JobSkipped)
			}
		} else {
			o.setJobStateLocked(run, jobName, JobSkipped)
		}
	}

	if jobsStarted == 0 {
		if o.hasActiveJobs(run) {
			// Downstream jobs are already in flight (e.g. enqueued by a task
			// result that raced ahead); let them finish the run.
			if run.State == RunPending {
				o.setRunStateLocked(run, RunRunning)
			}
		} else {
			o.setRunStateLocked(run, RunSucceeded)
			now := time.Now()
			run.FinishedAt = &now
			notify = true
		}
	}

	snapshot := cloneRun(run)
	o.mu.Unlock()
	o.persistRun(snapshot)

	if notify {
		o.notifyRunFinished(run)
	}
}

func (o *Orchestrator) canRunJob(cfg *PipelineConfig, run *PipelineRun, jobName string, event WebhookEvent, affected []string) bool {
	job, ok := cfg.Jobs[jobName]
	if !ok {
		return false
	}

	if job.If != "" && !o.evaluateCondition(job.If, run, affected) {
		return false
	}

	return true
}

func (o *Orchestrator) evaluateCondition(condition string, run *PipelineRun, affected []string) bool {
	if condition == "always()" || condition == "" {
		return true
	}
	if condition == "failure()" {
		return run.State == RunFailed
	}
	if condition == "success()" {
		return run.State != RunFailed
	}
	if condition == "cancelled()" {
		return run.State == RunCancelled
	}
	if condition == "affected != ''" {
		return len(affected) > 0
	}
	return true
}

// enqueueJobTasks enqueues the tasks for one job of a run, expanding any
// matrix strategy. It returns the number of tasks enqueued; zero means
// the job resolved to an empty matrix and should be skipped.
func (o *Orchestrator) enqueueJobTasks(run *PipelineRun, cfg *PipelineConfig, jobName string, affected []string) int {
	job, ok := cfg.Jobs[jobName]
	if !ok {
		return 0
	}

	if job.Strategy != nil && len(job.Strategy.Matrix) > 0 {
		matrixCombos, err := expandMatrix(job.Strategy.Matrix, func(expr string) ([]string, bool) {
			return resolveNeedsOutputExpr(expr, run)
		})
		if err != nil {
			o.logger.Error("matrix expansion failed", "job", jobName, "error", err)
			return 0
		}
		for _, combo := range matrixCombos {
			task := o.buildTask(run, jobName, job, combo)
			if err := o.queue.EnqueueTask(run.RunID, task); err != nil {
				o.logger.Error("enqueue task failed", "job", jobName, "error", err)
				continue
			}
			o.rememberTaskLocked(task)
		}
		return len(matrixCombos)
	}

	task := o.buildTask(run, jobName, job, nil)
	if err := o.queue.EnqueueTask(run.RunID, task); err != nil {
		o.logger.Error("enqueue task failed", "job", jobName, "error", err)
	} else {
		o.rememberTaskLocked(task)
	}
	return 1
}

// rememberTaskLocked stores a copy of an enqueued task so a later retry can
// reuse the exact steps, runner and matrix expansion. Callers must hold o.mu.
func (o *Orchestrator) rememberTaskLocked(task *Task) {
	if task == nil || task.TaskID == "" {
		return
	}
	copied := *task
	copied.Steps = append([]StepConfig(nil), task.Steps...)
	if task.Env != nil {
		copied.Env = make(map[string]string, len(task.Env))
		for k, v := range task.Env {
			copied.Env[k] = v
		}
	}
	copied.Affected = append([]string(nil), task.Affected...)
	copied.ChangedFiles = append([]string(nil), task.ChangedFiles...)
	o.tasks[task.TaskID] = &copied
}

// retryTaskLocked builds a replacement task for a failed task. It prefers the
// original task definition and falls back to the job config if the task is no
// longer known (for example after a process restart). Callers must hold o.mu.
func (o *Orchestrator) retryTaskLocked(run *PipelineRun, jobName, taskID string, retries int) *Task {
	var retry *Task
	if original := o.tasks[taskID]; original != nil {
		copied := *original
		copied.Steps = append([]StepConfig(nil), original.Steps...)
		if original.Env != nil {
			copied.Env = make(map[string]string, len(original.Env))
			for k, v := range original.Env {
				copied.Env[k] = v
			}
		}
		copied.Affected = append([]string(nil), original.Affected...)
		copied.ChangedFiles = append([]string(nil), original.ChangedFiles...)
		copied.TaskID = ""
		retry = &copied
	} else if cfg := o.configs[run.PipelineName]; cfg != nil {
		if job, ok := cfg.Jobs[jobName]; ok {
			retry = o.buildTask(run, jobName, job, nil)
		}
	}
	if retry == nil {
		return nil
	}
	retry.MaxRetries = retries
	if retry.TimeoutSec == 0 {
		retry.TimeoutSec = 600
	}
	return retry
}

// resolveNeedsOutputExpr resolves a ${{ needs.<job>.outputs.<key> }}
// expression against the completed jobs of the run. It returns the
// comma-separated output split into values; false when the expression
// does not match the needs-outputs pattern.
func resolveNeedsOutputExpr(expr string, run *PipelineRun) ([]string, bool) {
	expr = strings.TrimSpace(expr)
	if !strings.HasPrefix(expr, "${{ needs.") || !strings.HasSuffix(expr, " }}") {
		return nil, false
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(expr, "${{ needs."), " }}")
	parts := strings.Split(inner, ".outputs.")
	if len(parts) != 2 {
		return nil, false
	}
	neededJob, key := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if neededJob == "" || key == "" {
		return nil, false
	}
	if job, ok := run.Jobs[neededJob]; ok && job.Outputs != nil {
		if value, ok := job.Outputs[key]; ok {
			return splitOutputList(value), true
		}
	}
	return nil, true
}

// splitOutputList splits a comma-separated output value into trimmed,
// non-empty entries.
func splitOutputList(value string) []string {
	var result []string
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" {
			result = append(result, entry)
		}
	}
	return result
}

func (o *Orchestrator) buildTask(run *PipelineRun, jobName string, job JobConfig, matrixVars map[string]string) *Task {
	steps := make([]StepConfig, len(job.Steps))
	copy(steps, job.Steps)

	needsOutputs := needsOutputResolver(run)
	for i := range steps {
		for k, v := range matrixVars {
			steps[i].Run = replaceVar(steps[i].Run, "matrix."+k, v)
		}
		steps[i].Run = substituteNeedsOutputs(steps[i].Run, needsOutputs)
	}

	timeout := job.TimeoutMinutes * 60
	if timeout == 0 {
		timeout = 600
	}

	return &Task{
		RunID:        run.RunID,
		JobName:      jobName,
		RunnerType:   job.RunsOn,
		Steps:        steps,
		TimeoutSec:   timeout,
		MaxRetries:   2,
		Affected:     run.Affected,
		ChangedFiles: run.ChangedFiles,
	}
}

// needsOutputResolver builds a "<job>.outputs.<key>" → output lookup.
func needsOutputResolver(run *PipelineRun) map[string]string {
	resolver := make(map[string]string)
	for jobName, job := range run.Jobs {
		for key, value := range job.Outputs {
			resolver[jobName+".outputs."+key] = value
		}
	}
	return resolver
}

// substituteNeedsOutputs replaces all ${{ needs.<job>.outputs.<key> }}
// occurrences in a step command with the corresponding upstream output.
func substituteNeedsOutputs(s string, resolver map[string]string) string {
	if !strings.Contains(s, "${{ needs.") {
		return s
	}
	for key, value := range resolver {
		s = replaceVar(s, "needs."+key, value)
	}
	return s
}

func (o *Orchestrator) OnTaskResult(ctx context.Context, result *TaskResult) {
	// Fast path: the cache knows this run belongs to another router, so skip
	// the snapshot read entirely.
	o.mu.RLock()
	owner := ""
	if cached := o.cachedRuns[result.RunID]; cached != nil {
		owner = cached.Owner
	}
	o.mu.RUnlock()
	if owner != "" && o.owner != "" && owner != o.owner {
		return
	}

	o.mu.Lock()
	run, ok := o.runs[result.RunID]
	if !ok {
		pipeline := o.runPipelines[result.RunID]
		store := o.runStore
		o.mu.Unlock()
		if store == nil {
			return
		}
		var (
			loaded *PipelineRun
			err    error
		)
		if pipeline != "" {
			loaded, err = store.LoadRun(pipeline, result.RunID)
		} else {
			loaded, err = store.FindRun(result.RunID)
		}
		if err != nil || loaded == nil {
			return
		}
		o.IngestRunSnapshot(loaded)
		o.mu.Lock()
		if existing, exists := o.runs[result.RunID]; exists {
			run = existing
		} else {
			o.runs[result.RunID] = loaded
			run = loaded
		}
	}
	// Only the router that created the run advances it. Other routers keep
	// the snapshot for display but must not enqueue duplicate downstream jobs.
	if run.Owner != "" && o.owner != "" && run.Owner != o.owner {
		o.mu.Unlock()
		return
	}

	prevState := run.State

	job, ok := run.Jobs[result.JobName]
	if !ok {
		o.mu.Unlock()
		return
	}

	switch result.State {
	case JobSucceeded:
		job.State = JobSucceeded
		job.WorkerID = result.WorkerID
		job.ExitCode = result.ExitCode
		job.Outputs = result.Outputs
		job.FinishedAt = &result.EndedAt
		o.advancePipeline(ctx, run)

	case JobFailed:
		job.Retries++
		if job.Retries < job.MaxRetries {
			job.State = JobRunning
			o.logger.Info("retrying job", "job", result.JobName, "retry", job.Retries)
			retry := o.retryTaskLocked(run, result.JobName, result.TaskID, job.MaxRetries-job.Retries)
			if retry == nil {
				o.logger.Error("retry task unavailable", "job", result.JobName)
				job.State = JobFailed
			} else if err := o.queue.EnqueueTask(result.RunID, retry); err != nil {
				o.logger.Error("retry enqueue failed", "job", result.JobName, "error", err)
				job.State = JobFailed
			} else {
				o.rememberTaskLocked(retry)
			}
		} else {
			job.State = JobFailed
			job.Error = result.Error
			job.WorkerID = result.WorkerID
			job.ExitCode = result.ExitCode
			o.setRunStateLocked(run, RunFailed)
			now := time.Now()
			run.FinishedAt = &now
		}
	}

	newState := run.State
	snapshot := cloneRun(run)
	o.mu.Unlock()
	o.persistRun(snapshot)

	if !isTerminalRunState(prevState) && isTerminalRunState(newState) {
		o.notifyRunFinished(run)
	}
}

// notifyRunFinished invokes the run-finished callback with a snapshot of
// the run. The snapshot is taken under the lock so it never races with the
// run's state transitions.
func (o *Orchestrator) notifyRunFinished(run *PipelineRun) {
	o.mu.RLock()
	fn := o.onRunFinished
	if fn == nil {
		o.mu.RUnlock()
		return
	}
	cloned := cloneRun(run)
	o.mu.RUnlock()

	go fn(cloned)
}

func isTerminalRunState(state RunState) bool {
	return state == RunSucceeded || state == RunFailed || state == RunCancelled
}

// repoFullNameFromURL extracts the "owner/repo" identity from a repository
// URL such as https://github.com/org/repo or https://gitlab.com/group/repo.git.
func repoFullNameFromURL(repoURL string) string {
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		return ""
	}
	if u, err := url.Parse(repoURL); err == nil && u.Path != "" {
		repoURL = u.Path
	}
	repoURL = strings.TrimPrefix(repoURL, "/")
	repoURL = strings.TrimSuffix(repoURL, ".git")
	parts := strings.Split(repoURL, "/")
	if len(parts) < 2 {
		return ""
	}
	return strings.Join(parts[len(parts)-2:], "/")
}

func (o *Orchestrator) advancePipeline(ctx context.Context, run *PipelineRun) {
	cfg, ok := o.configs[run.PipelineName]
	if !ok {
		return
	}

	completed := make(map[string]bool)
	for name, job := range run.Jobs {
		if job.State == JobSucceeded || job.State == JobSkipped || job.State == JobFailed || job.State == JobCancelled {
			completed[name] = true
		}
	}

	// Advance to a fixpoint: a job that resolves to an empty matrix is
	// skipped immediately and may unblock its own downstream jobs in the
	// same pass.
	maxPasses := len(run.Jobs) + 1
	for pass := 0; pass < maxPasses; pass++ {
		progressed := false
		for jobName, job := range run.Jobs {
			if job.State != JobPending {
				continue
			}
			if !cfg.AllNeedsSatisfied(jobName, completed) {
				continue
			}
			enqueued := o.enqueueJobTasks(run, cfg, jobName, run.Affected)
			if enqueued > 0 {
				o.setJobStateLocked(run, jobName, JobRunning)
				// Mark the run in progress so a concurrently starting
				// executeRun does not re-initialize already-handled jobs.
				if run.State == RunPending {
					o.setRunStateLocked(run, RunRunning)
					if run.StartedAt == nil {
						now := time.Now()
						run.StartedAt = &now
					}
				}
			} else {
				o.setJobStateLocked(run, jobName, JobSkipped)
				completed[jobName] = true
			}
			progressed = true
		}
		if !progressed {
			break
		}
	}

	// The run is finished once every job reached a terminal state.
	allDone := true
	for _, job := range run.Jobs {
		if !completed[job.JobName] && job.State != JobSucceeded && job.State != JobSkipped && job.State != JobFailed && job.State != JobCancelled {
			allDone = false
			break
		}
	}

	if allDone {
		if o.anyJobFailed(run) {
			o.setRunStateLocked(run, RunFailed)
		} else {
			o.setRunStateLocked(run, RunSucceeded)
		}
		now := time.Now()
		run.FinishedAt = &now
	}
}

func (o *Orchestrator) CancelRun(runID string) error {
	o.mu.Lock()

	run, ok := o.runs[runID]
	if !ok {
		o.mu.Unlock()
		return fmt.Errorf("run not found: %s", runID)
	}

	if isTerminalRunState(run.State) {
		o.mu.Unlock()
		return fmt.Errorf("run already finished: %s", run.State)
	}

	o.cancelRunLocked(run)
	snapshot := cloneRun(run)
	o.mu.Unlock()
	o.persistRun(snapshot)

	o.notifyRunFinished(run)
	return nil
}

// cloneRun returns a snapshot of run with copied Jobs and Affected slices.

func (o *Orchestrator) cancelRunLocked(run *PipelineRun) {
	run.State = RunCancelled
	now := time.Now()
	run.FinishedAt = &now
	for _, job := range run.Jobs {
		if job.State == JobPending || job.State == JobClaimed || job.State == JobRunning {
			job.State = JobCancelled
		}
	}
}

func (o *Orchestrator) GetRun(runID string) (*PipelineRun, error) {
	o.mu.RLock()
	run, ok := o.runs[runID]
	pipeline := o.runPipelines[runID]
	cached, cachedOK := o.cachedRuns[runID]
	store := o.runStore
	o.mu.RUnlock()
	if ok {
		return cloneRun(run), nil
	}
	if cachedOK && cached != nil {
		return cloneRun(cached), nil
	}
	if store == nil {
		return nil, fmt.Errorf("run not found: %s", runID)
	}
	var (
		loaded *PipelineRun
		err    error
	)
	if pipeline != "" {
		loaded, err = store.LoadRun(pipeline, runID)
	} else {
		loaded, err = store.FindRun(runID)
	}
	if err != nil || loaded == nil {
		return nil, fmt.Errorf("run not found: %s", runID)
	}
	o.IngestRunSnapshot(loaded)
	return cloneRun(loaded), nil
}

func cloneRun(run *PipelineRun) *PipelineRun {
	if run == nil {
		return nil
	}
	cloned := *run
	cloned.Affected = append([]string(nil), run.Affected...)
	cloned.Jobs = make(map[string]*JobStatus, len(run.Jobs))
	for k, v := range run.Jobs {
		vc := *v
		cloned.Jobs[k] = &vc
	}
	return &cloned
}

func (o *Orchestrator) ListRuns(pipelineName string, limit int) []*PipelineRun {
	o.mu.RLock()
	seen := make(map[string]*PipelineRun, len(o.runHistory)+len(o.cachedRuns))
	for i := len(o.runHistory) - 1; i >= 0; i-- {
		run := o.runHistory[i]
		if run == nil {
			continue
		}
		if pipelineName != "" && run.PipelineName != pipelineName {
			continue
		}
		if _, ok := seen[run.RunID]; ok {
			continue
		}
		seen[run.RunID] = cloneRun(run)
	}
	for runID, run := range o.runs {
		if run == nil {
			continue
		}
		if pipelineName != "" && run.PipelineName != pipelineName {
			continue
		}
		if _, ok := seen[runID]; !ok {
			seen[runID] = cloneRun(run)
		}
	}
	for runID, run := range o.cachedRuns {
		if run == nil {
			continue
		}
		if pipelineName != "" && run.PipelineName != pipelineName {
			continue
		}
		if _, ok := seen[runID]; !ok {
			seen[runID] = cloneRun(run)
		}
	}
	o.mu.RUnlock()

	result := make([]*PipelineRun, 0, len(seen))
	for _, run := range seen {
		result = append(result, run)
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].CreatedAt.After(result[j].CreatedAt)
		}
		return result[i].RunID > result[j].RunID
	})
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result
}

func (o *Orchestrator) GetStats(pipelineName string) PipelineStats {
	runs := o.ListRuns(pipelineName, 0)

	stats := PipelineStats{}
	var durations []int64

	for _, run := range runs {
		stats.TotalRuns++
		switch run.State {
		case RunSucceeded:
			stats.SucceededRuns++
		case RunFailed:
			stats.FailedRuns++
		}

		if run.StartedAt != nil && run.FinishedAt != nil {
			d := run.FinishedAt.Sub(*run.StartedAt).Milliseconds()
			durations = append(durations, d)
		}
	}

	if stats.TotalRuns > 0 {
		stats.SuccessRate = float64(stats.SucceededRuns) / float64(stats.TotalRuns) * 100
	}

	if len(durations) > 0 {
		var total int64
		for _, d := range durations {
			total += d
		}
		stats.AvgDurationMs = total / int64(len(durations))
		stats.P50DurationMs = percentile(durations, 50)
		stats.P95DurationMs = percentile(durations, 95)
	}

	return stats
}

func (o *Orchestrator) PipelineConfigs() map[string]*PipelineConfig {
	o.mu.RLock()
	defer o.mu.RUnlock()
	result := make(map[string]*PipelineConfig, len(o.configs))
	for k, v := range o.configs {
		result[k] = v
	}
	return result
}

func (o *Orchestrator) setRunStateLocked(run *PipelineRun, state RunState) {
	run.State = state
	if isTerminalRunState(state) {
		for taskID, task := range o.tasks {
			if task != nil && task.RunID == run.RunID {
				delete(o.tasks, taskID)
			}
		}
	}
}

func (o *Orchestrator) setJobStateLocked(run *PipelineRun, jobName string, state JobState) {
	if job, ok := run.Jobs[jobName]; ok {
		job.State = state
	}
}

func (o *Orchestrator) hasActiveJobs(run *PipelineRun) bool {
	for _, job := range run.Jobs {
		switch job.State {
		case JobPending, JobClaimed, JobRunning:
			return true
		}
	}
	return false
}

func (o *Orchestrator) anyJobFailed(run *PipelineRun) bool {
	for _, job := range run.Jobs {
		if job.State == JobFailed {
			return true
		}
	}
	return false
}

func (o *Orchestrator) addToHistory(run *PipelineRun) {
	o.runHistory = append(o.runHistory, run)
	if len(o.runHistory) > o.maxHistory {
		o.runHistory = o.runHistory[1:]
	}
}

// expandMatrix computes the matrix combinations. Static values are used
// as-is; expression values are resolved through the supplied resolver
// (typically needs-outputs) and split on commas. An error is returned
// when an expression cannot be resolved against any known output.
func expandMatrix(m MatrixConfig, resolve func(expr string) ([]string, bool)) ([]map[string]string, error) {
	if len(m) == 0 {
		return nil, nil
	}

	var keys []string
	var values [][]string
	for k, v := range m {
		keys = append(keys, k)
		if v.Expr != "" {
			resolved, ok := resolve(v.Expr)
			if !ok {
				return nil, fmt.Errorf("unresolved matrix expression %q", v.Expr)
			}
			values = append(values, resolved)
			continue
		}
		if len(v.Static) == 0 {
			return nil, nil
		}
		values = append(values, v.Static)
	}

	var result []map[string]string
	expandMatrixRecursive(&result, keys, values, make(map[string]string), 0)
	return result, nil
}

func expandMatrixRecursive(result *[]map[string]string, keys []string, values [][]string, current map[string]string, depth int) {
	if depth == len(keys) {
		combo := make(map[string]string, len(current))
		for k, v := range current {
			combo[k] = v
		}
		*result = append(*result, combo)
		return
	}
	for _, val := range values[depth] {
		current[keys[depth]] = val
		expandMatrixRecursive(result, keys, values, current, depth+1)
	}
}

func replaceVar(s, varName, value string) string {
	placeholder := "${{ " + varName + " }}"
	return stringsReplace(s, placeholder, value)
}

func stringsReplace(s, old, new string) string {
	result := ""
	for {
		idx := indexOf(s, old)
		if idx < 0 {
			result += s
			break
		}
		result += s[:idx] + new
		s = s[idx+len(old):]
	}
	return result
}

func indexOf(s, substr string) int {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

func percentile(durations []int64, p int) int64 {
	if len(durations) == 0 {
		return 0
	}
	sorted := make([]int64, len(durations))
	copy(sorted, durations)

	for i := 0; i < len(sorted); i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[i] > sorted[j] {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}

	idx := len(sorted) * p / 100
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
