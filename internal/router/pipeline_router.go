package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/pipeline"
	"github.com/radryc/monofs/internal/router/workspacepr"
)

const pipelinePrincipalID = "monofs-pipeline"
const pipelineConfigsPrefix = "/.pipelines"
const pipelineQueuesPrefix = "/.queues/pipeline"

// isPipelineConfigPath excludes durable run snapshots stored alongside the
// configs under /.pipelines/.runs/.
func isPipelineConfigPath(logicalPath string) bool {
	if logicalPath == pipelineConfigsPrefix {
		return false
	}
	if !strings.HasPrefix(logicalPath, pipelineConfigsPrefix+"/") {
		return false
	}
	rest := strings.TrimPrefix(logicalPath, pipelineConfigsPrefix+"/")
	return rest != "" && !strings.HasPrefix(rest, ".runs/")
}

const pipelineResultsMarker = "/.results/"
const pipelinePackagesMetaPath = "/monofs-packages.yaml"

// pipelinePrincipalToken authenticates the in-process pipeline client to the
// router. Set MONOFS_PIPELINE_TOKEN when an external worker needs a stable
// token; otherwise a random per-process token is generated.
var pipelinePrincipalToken = loadPipelinePrincipalToken()

func loadPipelinePrincipalToken() string {
	if token := strings.TrimSpace(os.Getenv("MONOFS_PIPELINE_TOKEN")); token != "" {
		return token
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic("monofs: generate pipeline principal token: " + err.Error())
	}
	return hex.EncodeToString(buf[:])
}

func (r *Router) initPipeline(logger *slog.Logger) {
	r.guardianPrincipals.upsertConnectedClient(
		pipelinePrincipalID,
		pipelinePrincipalToken,
		"pipeline",
		"MonoFS Pipeline Orchestrator",
		"",
	)

	kvsClient := &routerKVSClient{router: r}
	queue := pipeline.NewTaskQueue(kvsClient)
	orch := pipeline.NewOrchestrator(queue, logger.With("component", "pipeline"))
	// Persist run snapshots under /.pipelines/.runs/ so any router can serve
	// run history. Ownership keeps only the creating router advancing the DAG.
	orch.SetRunStore(pipeline.NewKVRunStore(kvsClient))
	orch.SetOwner(strings.TrimSpace(r.config.RouterName))
	// Prime the shared run cache and keep it fresh. Run snapshot change
	// events update it immediately; the timer covers missed events.
	orch.StartRunHistorySync(r.stopUI, 60*time.Second)
	orch.SetOnRunFinished(func(run *pipeline.PipelineRun) {
		r.onPipelineRunFinished(run, logger)
	})
	r.pipelineOrchestrator = orch
	r.pipelineTaskQueue = queue

	wh := pipeline.NewWebhookHandler(
		orch,
		pipeline.WebhookConfig{
			GitHubSecret: os.Getenv("MONOFS_GITHUB_WEBHOOK_SECRET"),
			GitLabSecret: os.Getenv("MONOFS_GITLAB_WEBHOOK_SECRET"),
		},
		"monofs-packages.yaml",
	)
	wh.SetMetaLoader(func() ([]byte, error) {
		content, _, err := r.readPipelinePath(pipelinePackagesMetaPath)
		return content, err
	})
	// Webhook pushes also signal upstream repository changes for the
	// auto-refresh re-ingest path.
	wh.SetRepoChangedHandler(func(repoURL, branch, sha string) {
		r.enqueueUpstreamRefresh(repoURL)
	})
	r.pipelineWebhookHandler = wh

	if err := r.loadPipelinesFromKVS(logger); err != nil {
		logger.Warn("initial pipeline load failed", "error", err)
	}

	go r.watchPipelinesFromKVS(logger)
	go r.watchPipelineResults(logger)

	logger.Info("pipeline orchestrator initialized — configs read from /.pipelines/")
}

// watchPipelineResults advances the pipeline DAG as workers publish task
// results. Workers write results into /.queues/pipeline/<run>/.results/,
// which fans out as guardian change events with inline content.
func (r *Router) watchPipelineResults(logger *slog.Logger) {
	logger.Info("watching for pipeline task results", "prefix", pipelineQueuesPrefix)

	sub, id := r.subscribeGuardianLogicalChanges([]string{pipelineQueuesPrefix}, true)
	defer r.unsubscribeGuardianLogicalChanges(id)

	for {
		select {
		case event, ok := <-sub:
			if !ok {
				return
			}
			r.handlePipelineResultEvent(event, logger)
		case <-r.stopUI:
			return
		}
	}
}

func (r *Router) handlePipelineResultEvent(event *pb.GuardianChangeEvent, logger *slog.Logger) {
	if event == nil {
		return
	}
	switch event.GetType() {
	case pb.ChangeType_ADDED, pb.ChangeType_MODIFIED:
	default:
		return
	}

	logicalPath := event.GetLogicalPath()
	if !strings.Contains(logicalPath, pipelineResultsMarker) {
		return
	}

	content := event.GetInlineContent()
	if len(content) == 0 {
		var err error
		content, _, err = r.readPipelinePath(logicalPath)
		if err != nil {
			logger.Warn("pipeline result event has no readable content",
				"path", logicalPath, "error", err)
			return
		}
	}

	var result pipeline.TaskResult
	if err := json.Unmarshal(content, &result); err != nil {
		logger.Warn("unmarshal pipeline task result failed",
			"path", logicalPath, "error", err)
		return
	}
	if result.RunID == "" || result.JobName == "" {
		return
	}

	logger.Debug("pipeline task result received",
		"run_id", result.RunID, "job", result.JobName, "state", result.State)

	r.pipelineOrchestrator.OnTaskResult(context.Background(), &result)
}

// onPipelineRunFinished cleans up the finished run's queue state and
// reports the outcome as a commit status to the originating forge.
func (r *Router) onPipelineRunFinished(run *pipeline.PipelineRun, logger *slog.Logger) {
	if run == nil {
		return
	}

	if r.pipelineTaskQueue != nil {
		if err := r.pipelineTaskQueue.CleanupRun(run.RunID); err != nil {
			logger.Warn("pipeline queue cleanup failed", "run_id", run.RunID, "error", err)
		}
	}

	r.reportPipelineStatus(run, logger)
}

func (r *Router) reportPipelineStatus(run *pipeline.PipelineRun, logger *slog.Logger) {
	if run == nil || strings.TrimSpace(run.RepoURL) == "" || strings.TrimSpace(run.CommitSHA) == "" {
		return
	}
	state := workspacepr.CheckStateFailure
	switch run.State {
	case pipeline.RunPending, pipeline.RunRunning:
		state = workspacepr.CheckStatePending
	case pipeline.RunSucceeded:
		state = workspacepr.CheckStateSuccess
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.reportCheck(ctx, logger, run.RepoURL, run.CommitSHA, "monofs/"+run.PipelineName, state,
		"MonoFS pipeline "+run.PipelineName+": "+string(run.State), "")
}

// reportCheck posts a commit status to the repository's forge. It resolves
// per-repo tokens, supports self-hosted GitLab, and never fails a pipeline.
func (r *Router) reportCheck(ctx context.Context, logger *slog.Logger, repoURL, sha, name string, state workspacepr.CheckState, description, detailsURL string) {
	githubToken, gitlabToken := workspacepr.TokensForRepo(repoURL)
	provider, err := workspacepr.DetectProvider(repoURL, os.Getenv("MONOFS_GITLAB_BASE_URL"), githubToken, gitlabToken)
	if err != nil {
		logger.Warn("check provider unavailable", "repo", repoURL, "error", err)
		return
	}
	if err := provider.ReportCheck(ctx, workspacepr.CheckRequest{
		RepoCloneURL: repoURL,
		SHA:          sha,
		Name:         name,
		State:        state,
		Description:  description,
		DetailsURL:   detailsURL,
	}); err != nil {
		logger.Warn("check report failed", "repo", repoURL, "check", name, "error", err)
	}
}

func (r *Router) loadPipelinesFromKVS(logger *slog.Logger) error {
	versions := r.guardianVersions.ListCurrentUnderPrefix(pipelineConfigsPrefix, 1000)

	if len(versions) == 0 {
		return nil
	}

	for _, version := range versions {
		if version == nil || version.GetTombstone() {
			continue
		}

		logicalPath := version.GetLogicalPath()
		if !isPipelineConfigPath(logicalPath) {
			continue
		}
		stored, exists := r.guardianVersions.CurrentVersion(logicalPath)
		if !exists || stored == nil || stored.Tombstone {
			continue
		}
		content := stored.Content
		if len(content) == 0 {
			// Asset-path records are metadata-only in the shared KVS backend.
			// Read the content from the Guardian node (or its cache) instead
			// of skipping configs that this router did not write.
			loaded, _, readErr := r.readPipelinePath(logicalPath)
			if readErr != nil {
				logger.Warn("read pipeline config failed", "path", logicalPath, "error", readErr)
				continue
			}
			content = loaded
		}

		cfg, err := pipeline.ParseConfig(content)
		if err != nil {
			logger.Warn("skip invalid pipeline config",
				"path", logicalPath,
				"error", err,
			)
			continue
		}
		r.pipelineOrchestrator.RegisterPipeline(cfg)
		if r.pipelineWebhookHandler != nil {
			r.pipelineWebhookHandler.RegisterPipeline(cfg)
		}
		logger.Debug("loaded pipeline", "name", cfg.Name)
	}

	return nil
}

func (r *Router) watchPipelinesFromKVS(logger *slog.Logger) {
	logger.Info("watching for pipeline config changes", "prefix", pipelineConfigsPrefix)

	sub, id := r.subscribeGuardianLogicalChanges([]string{pipelineConfigsPrefix}, true)
	defer r.unsubscribeGuardianLogicalChanges(id)
	// The KVS backend may not have reported healthy nodes when initPipeline
	// first loaded configs. Re-scan periodically so a router that starts
	// before the backend converges still registers the shared configs.
	rescan := time.NewTicker(30 * time.Second)
	defer rescan.Stop()

	for {
		select {
		case event, ok := <-sub:
			if !ok {
				return
			}
			logicalPath := event.GetLogicalPath()
			if logicalPath == "" {
				continue
			}
			if strings.Contains(logicalPath, "/.runs/") {
				if event.GetType() == pb.ChangeType_ADDED || event.GetType() == pb.ChangeType_MODIFIED {
					var run pipeline.PipelineRun
					if json.Unmarshal(event.GetInlineContent(), &run) == nil && run.RunID != "" {
						r.pipelineOrchestrator.IngestRunSnapshot(&run)
					}
				}
				continue
			}
			if !isPipelineConfigPath(logicalPath) {
				continue
			}

			switch event.GetType() {
			case pb.ChangeType_ADDED, pb.ChangeType_MODIFIED:
				content := event.GetInlineContent()
				if len(content) == 0 {
					logger.Warn("pipeline change event has no inline content", "path", logicalPath)
					continue
				}
				cfg, err := pipeline.ParseConfig(content)
				if err != nil {
					logger.Warn("invalid pipeline config in change event",
						"path", logicalPath, "error", err,
					)
					continue
				}
				r.pipelineOrchestrator.RegisterPipeline(cfg)
				if r.pipelineWebhookHandler != nil {
					r.pipelineWebhookHandler.RegisterPipeline(cfg)
				}
				logger.Info("pipeline registered from change event", "name", cfg.Name)

			case pb.ChangeType_DELETED:
				current, exists := r.guardianVersions.CurrentVersion(logicalPath)
				if !exists || current.Tombstone {
					r.pipelineOrchestrator.UnregisterPipeline(logicalPath)
					logger.Info("pipeline unregistered", "path", logicalPath)
				}
			}
		case <-rescan.C:
			if err := r.loadPipelinesFromKVS(logger); err != nil {
				logger.Warn("pipeline config rescan failed", "error", err)
			}
		case <-r.stopUI:
			return
		}
	}
}

type routerKVSClient struct {
	router *Router
}

func (c *routerKVSClient) Write(logicalPath string, content []byte, expectedVersionID string) (string, error) {
	return c.router.writePipelinePath(logicalPath, content, expectedVersionID)
}

func (c *routerKVSClient) Read(logicalPath string) ([]byte, string, error) {
	return c.router.readPipelinePath(logicalPath)
}

func (c *routerKVSClient) Delete(logicalPath string) error {
	return c.router.deletePipelinePath(logicalPath)
}

func (c *routerKVSClient) List(logicalDir string) ([]string, error) {
	return c.router.listPipelinePath(logicalDir)
}

func (r *Router) subscribeGuardianLogicalChanges(prefixes []string, includeInline bool) (<-chan *pb.GuardianChangeEvent, uint64) {
	r.guardianLogicalChangeSubsMu.Lock()
	defer r.guardianLogicalChangeSubsMu.Unlock()

	id := r.guardianLogicalChangeSeq.Add(1)
	ch := make(chan *pb.GuardianChangeEvent, 128)

	r.guardianLogicalChangeSubs[id] = &guardianLogicalChangeSubscriber{
		id:                 id,
		logicalPrefixes:    prefixes,
		events:             ch,
		includeInlineBytes: includeInline,
	}

	return ch, id
}

func (r *Router) unsubscribeGuardianLogicalChanges(id uint64) {
	r.guardianLogicalChangeSubsMu.Lock()
	defer r.guardianLogicalChangeSubsMu.Unlock()
	if sub, ok := r.guardianLogicalChangeSubs[id]; ok {
		close(sub.events)
		delete(r.guardianLogicalChangeSubs, id)
	}
}
