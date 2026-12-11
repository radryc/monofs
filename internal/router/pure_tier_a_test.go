package router

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/router/pipeline"
	"github.com/radryc/monofs/internal/router/workspacepr"
)

// --- guardian path mapper ------------------------------------------------

func TestTierAGuardianPathMapperTable(t *testing.T) {
	normalizeCases := []struct {
		in   string
		want string
		err  bool
	}{
		{"", "", true},
		{"/", "", true},
		{".", "", true},
		{"/partitions/x", "/partitions/x", false},
		{"partitions/x", "/partitions/x", false},
		{"/partitions/..hidden/x", "", true},
	}
	for _, tt := range normalizeCases {
		got, err := normalizeGuardianLogicalPath(tt.in)
		if (err != nil) != tt.err || (!tt.err && got != tt.want) {
			t.Errorf("normalize(%q) = %q, %v", tt.in, got, err)
		}
	}

	badMaps := []string{
		"/partitions",
		"/partitions/",
		"/doctor",
		"/doctor/",
		"/unknown/x",
		"/",
	}
	for _, logical := range badMaps {
		if _, err := mapGuardianLogicalPath(logical); err == nil {
			t.Errorf("mapGuardianLogicalPath(%q) should fail", logical)
		}
	}

	good := []struct {
		logical string
		display string
		rel     string
	}{
		{"/partitions/genomics/intents/a.yaml", "guardian/genomics", "intents/a.yaml"},
		{"/doctor/v1/file.yaml", "doctor/v1", "file.yaml"},
		{"/.pipelines/ci.yml", "guardian-system", ".pipelines/ci.yml"},
		{"/.queues/pipeline/x", "guardian-system", ".queues/pipeline/x"},
		{"/.unknown/x", "", ""},
	}
	for _, tt := range good {
		mapped, err := mapGuardianLogicalPath(tt.logical)
		if tt.display == "" {
			if err == nil {
				t.Errorf("mapGuardianLogicalPath(%q) should fail", tt.logical)
			}
			continue
		}
		if err != nil {
			t.Errorf("mapGuardianLogicalPath(%q): %v", tt.logical, err)
			continue
		}
		if mapped.DisplayPath != tt.display || mapped.RelativePath != tt.rel || mapped.StorageID == "" {
			t.Errorf("mapGuardianLogicalPath(%q) = %+v", tt.logical, mapped)
		}
	}

	physical := []struct {
		display string
		rel     string
		want    string
		err     bool
	}{
		{"guardian-system", "", "", true},
		{"guardian-system", "notes.txt", "", true},
		{"guardian-system", ".pipelines/ci.yml", "/.pipelines/ci.yml", false},
		{"guardian-system", ".display/x", "/.display/x", false},
		{"guardian-system", ".runbooks/demo.yaml", "/.runbooks/demo.yaml", false},
		{"guardian-system", ".runs/runbook/run-1.json", "/.runs/runbook/run-1.json", false},
		{"guardian-system", ".supplychain/demo/app/sha256:abc/attestation.json", "/.supplychain/demo/app/sha256:abc/attestation.json", false},
		{"doctor/v1", "", "/doctor/v1", false},
		{"doctor/v1", "a.yaml", "/doctor/v1/a.yaml", false},
		{"doctor", "", "", true},
		{"doctor/a/b", "", "", true},
		{"guardian/genomics", "", "/partitions/genomics", false},
		{"guardian/genomics", "a.yaml", "/partitions/genomics/a.yaml", false},
		{"guardian/", "", "", true},
		{"github.com/acme/repo", "", "", true},
	}
	for _, tt := range physical {
		got, err := guardianLogicalPathFromPhysical(tt.display, tt.rel)
		if (err != nil) != tt.err || (!tt.err && got != tt.want) {
			t.Errorf("guardianLogicalPathFromPhysical(%q,%q) = %q %v", tt.display, tt.rel, got, err)
		}
	}

	if guardianDisplayPathJoin("a", "") != "a" || guardianDisplayPathJoin("a", "b") != "a/b" {
		t.Error("guardianDisplayPathJoin mismatch")
	}
}

// --- repository product links -------------------------------------------

func TestTierARepositoryLinks(t *testing.T) {
	if got := repositoryProductStoredURL("guardian/x", "https://g", "https://s"); got != "https://g" {
		t.Errorf("stored url = %q", got)
	}
	if got := repositoryProductStoredURL("guardian/x", "", "https://s"); got != "https://s" {
		t.Errorf("stored url fallback = %q", got)
	}
	if got := repositoryProductStoredURL("github.com/a/b", "", "https://s"); got != "" {
		t.Errorf("stored url non-guardian = %q", got)
	}

	bases := repositoryUIBases{}
	recordRepositoryUIBase(nil, "guardian", "http://x")
	recordRepositoryUIBase(&bases, "doctor", "http://doctor/")
	recordRepositoryUIBase(&bases, "guardian", "http://guardian")
	recordRepositoryUIBase(&bases, "guardian", "http://other")
	recordRepositoryUIBase(&bases, "guardian", "not-a-url")
	if bases.Doctor != "http://doctor" || bases.Guardian != "http://guardian" {
		t.Fatalf("bases = %+v", bases)
	}

	cases := []struct {
		display string
		stored  string
		kind    string
		url     string
	}{
		{"github.com/a/b", "", "", ""},
		{"docker-registry", "", "registry", "/registry"},
		{"docker-registry/acme/img", "", "registry", "/registry?q=acme%2Fimg"},
		{"guardian/genomics", "http://g", "guardian", "http://g?partition=genomics"},
		{"guardian/genomics", "", "guardian", "http://guardian?partition=genomics"},
		{"guardian/genomics/sub", "http://g/partitions/genomics", "guardian", "http://g/partitions?partition=genomics"},
		{"guardian/", "", "guardian", "http://guardian"},
		{"guardian/system", "not-a-url", "guardian", "http://guardian?partition=system"},
		{"doctor/v1", "http://doctor", "doctor", "http://doctor"},
		{"doctor/v1", "", "doctor", "http://doctor"},
		{"doctor/v1", "", "doctor", ""},
	}
	for _, tt := range cases {
		link := buildRepositoryProductLink(tt.display, tt.stored, bases)
		if link.Kind != tt.kind {
			t.Errorf("kind(%q) = %q, want %q", tt.display, link.Kind, tt.kind)
		}
		if tt.kind != "" && link.Label != repositoryProductLabel(tt.kind) {
			t.Errorf("label(%q) = %q", tt.display, link.Label)
		}
		if tt.url != "" && link.URL != tt.url {
			t.Errorf("url(%q,%q) = %q, want %q", tt.display, tt.stored, link.URL, tt.url)
		}
	}

	if repositoryPartitionName("github.com/a/b") != "" || repositoryPartitionName("guardian/x/y") != "x" {
		t.Error("repositoryPartitionName mismatch")
	}
	if !isHTTPURL("https://x") || isHTTPURL("ftp://x") || isHTTPURL("http://") || isHTTPURL("%%%") {
		t.Error("isHTTPURL mismatch")
	}
	if deep := guardianPartitionDeepLink("http://g/", "p"); deep != "http://g/?partition=p" {
		t.Errorf("deep link = %q", deep)
	}
	if deep := guardianPartitionDeepLink("://bad", "p"); deep != "" {
		t.Errorf("invalid deep link = %q", deep)
	}

	// Router-level UI bases pick up guardian clients and principals.
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.guardianClients["guardian-cli"] = &guardianClientState{clientID: "guardian-cli", role: "doctor", baseURL: "http://doctor"}
	got := r.repositoryUIBases()
	if got.Doctor != "http://doctor" {
		t.Fatalf("ui bases = %+v", got)
	}
}

// --- workspace ledger ----------------------------------------------------

func TestTierAWorkspaceLedger(t *testing.T) {
	nodes := startTierANodes(t, "node-a", "node-b")
	r, byID, cleanup := newTierANodeRouter(t, DefaultRouterConfig(), nodes...)
	defer cleanup()

	byID["node-a"].ledgerResponse = &pb.QueryLedgerResponse{
		Commits:       []*pb.LocalCommit{{LocalCommitId: "c1"}},
		PushOutcomes:  []*pb.PushOutcome{{WorkspaceId: "ws"}},
		RefreshEvents: []*pb.RefreshEvent{{}},
		TotalMatches:  3,
	}
	byID["node-b"].ledgerResponse = &pb.QueryLedgerResponse{Commits: []*pb.LocalCommit{{LocalCommitId: "c2"}}}

	// Workspace-scoped query routes to one node.
	resp, err := r.QueryLedger(context.Background(), &pb.QueryLedgerRequest{WorkspaceId: "ws"})
	if err != nil {
		t.Fatalf("QueryLedger(workspace): %v", err)
	}
	if len(resp.GetCommits()) == 0 {
		t.Fatalf("response = %+v", resp)
	}

	// Nil request fans out to every node and merges.
	resp, err = r.QueryLedger(context.Background(), nil)
	if err != nil {
		t.Fatalf("QueryLedger(nil): %v", err)
	}
	if len(resp.GetCommits()) != 2 || resp.GetTotalMatches() != 3 {
		t.Fatalf("merged response = %+v", resp)
	}

	// Empty workspace is rejected for appends.
	if err := r.appendPushOutcome(context.Background(), nil); err != nil {
		t.Fatalf("append nil: %v", err)
	}
	if err := r.appendPushOutcome(context.Background(), &pb.PushOutcome{}); err == nil {
		t.Fatal("expected workspace_id error")
	}

	// Append succeeds on the first accepting node.
	if err := r.appendPushOutcome(context.Background(), &pb.PushOutcome{WorkspaceId: "ws"}); err != nil {
		t.Fatalf("append: %v", err)
	}

	// All nodes rejecting surfaces an error.
	byID["node-a"].ledgerAppendFail = true
	byID["node-b"].ledgerAppendFail = true
	if err := r.appendPushOutcome(context.Background(), &pb.PushOutcome{WorkspaceId: "ws"}); err == nil {
		t.Fatal("expected append failure")
	}

	// Fan-out with no data is an error.
	byID["node-a"].ledgerResponse = nil
	byID["node-b"].ledgerResponse = nil
	if _, err := r.QueryLedger(context.Background(), &pb.QueryLedgerRequest{}); err == nil {
		t.Fatal("expected no ledger responses error")
	}

	// No healthy nodes.
	r.mu.Lock()
	for _, state := range r.nodes {
		state.info.Healthy = false
	}
	r.mu.Unlock()
	if _, err := r.QueryLedger(context.Background(), &pb.QueryLedgerRequest{}); err == nil {
		t.Fatal("expected no-nodes error")
	}
}

// --- subscribe helpers ---------------------------------------------------

func TestTierASubscribeHelpers(t *testing.T) {
	if got := normalizeGuardianPrefixes(nil); got != nil {
		t.Fatalf("nil prefixes = %v", got)
	}
	if got := normalizeGuardianPrefixes([]string{"", "a"}); got != nil {
		t.Fatalf("empty prefix should normalize to nil, got %v", got)
	}
	if got := normalizeGuardianPrefixes([]string{"/a/", "b"}); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("prefixes = %v", got)
	}

	if !matchesGuardianPrefixes("any", nil) || !matchesGuardianPrefixes("", []string{"a"}) {
		t.Fatal("empty prefixes should match")
	}
	if !matchesGuardianPrefixes("a/b", []string{"a"}) || !matchesGuardianPrefixes("a", []string{"a/b"}) {
		t.Fatal("prefix matching failed")
	}
	if matchesGuardianPrefixes("c/d", []string{"a"}) {
		t.Fatal("non-matching prefix should not match")
	}

	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	if r.isKnownChangeClient("") || r.isKnownChangeClient("ghost") {
		t.Fatal("unknown client should be rejected")
	}
	r.clients["c1"] = &clientState{info: &pb.ClientInfo{ClientId: "c1"}}
	if !r.isKnownChangeClient("c1") {
		t.Fatal("registered client should be known")
	}
	r.guardianClients["guardian-x"] = &guardianClientState{clientID: "guardian-x"}
	if !r.isKnownChangeClient("guardian-x") {
		t.Fatal("guardian client should be known")
	}

	// Publishing without subscribers is a no-op; nil is ignored.
	r.publishGuardianChange(nil)
	r.publishGuardianChange(&pb.ChangeEvent{StorageId: "s"})

	// Slow subscribers drop events instead of blocking.
	sub := &guardianChangeSubscriber{id: 1, storageID: "s", events: make(chan *pb.ChangeEvent, 1)}
	r.guardianChangeSubs[1] = sub
	r.publishGuardianChange(&pb.ChangeEvent{StorageId: "s"})
	r.publishGuardianChange(&pb.ChangeEvent{StorageId: "s"})
	if len(sub.events) != 1 {
		t.Fatalf("subscriber buffered %d events", len(sub.events))
	}
}

// --- aggregate helpers ---------------------------------------------------

func TestTierAAggregateHelpers(t *testing.T) {
	if _, _, err := aggregateSignal("bogus"); err == nil {
		t.Fatal("expected unknown signal error")
	}
	if _, sig, err := aggregateSignal("metrics"); err != nil || sig == "" {
		t.Fatalf("metrics signal: %v", err)
	}
	if _, sig, err := aggregateSignal("traces"); err != nil || sig == "" {
		t.Fatalf("traces signal: %v", err)
	}

	opCases := map[pb.AggregateOp]string{
		pb.AggregateOp_AGGREGATE_OP_COUNT: "count",
		pb.AggregateOp_AGGREGATE_OP_SUM:   "sum",
		pb.AggregateOp_AGGREGATE_OP_MIN:   "min",
		pb.AggregateOp_AGGREGATE_OP_MAX:   "max",
		pb.AggregateOp(99):                "99",
	}
	for op, want := range opCases {
		if got := string(aggregateOp(op)); got != want {
			t.Errorf("aggregateOp(%v) = %q, want %q", op, got, want)
		}
	}

	if _, err := decodeAggregateRows([]byte("{not json")); err == nil {
		t.Fatal("expected decode error")
	}
	rows, err := decodeAggregateRows([]byte(`[{"group":{"a":"b"},"values":{"count":2}}]`))
	if err != nil || len(rows) != 1 || rows[0].Group["a"] != "b" {
		t.Fatalf("decoded rows = %+v %v", rows, err)
	}

	if got := aggregateWireKey(map[string]string{"a": "1", "b": "2"}, []string{"b", "a"}); got != "b=2\x00a=1\x00" {
		t.Errorf("wire key = %q", got)
	}
	if got := aggregateWireKey(nil, nil); got != "" {
		t.Errorf("empty wire key = %q", got)
	}

	sum := mergeAggregateNumber(json.Number(""), json.Number("3"), "sum")
	if got := mergeAggregateNumber(sum, json.Number("4"), "sum"); got.String() != "7" {
		t.Errorf("sum merge = %s", got)
	}
	min := mergeAggregateNumber(json.Number("5"), json.Number("2"), "min")
	if min.String() != "2" {
		t.Errorf("min merge = %s", min)
	}
	max := mergeAggregateNumber(json.Number("5"), json.Number("9"), "max")
	if max.String() != "9" {
		t.Errorf("max merge = %s", max.String())
	}
	if got := mergeAggregateNumber(json.Number("1"), json.Number("2"), "count"); got.String() != "3" {
		t.Errorf("count merge = %s", got.String())
	}
	if formatFloat(1.5) == "" || formatFloat(2) == "" {
		t.Error("formatFloat returned empty")
	}
}

// --- pipeline status reporting ------------------------------------------

func TestTierAPipelineStatusReporting(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.initPipeline(r.logger)

	// Nil and incomplete runs are ignored.
	r.onPipelineRunFinished(nil, r.logger)
	r.reportPipelineStatus(nil, r.logger)
	r.reportPipelineStatus(&pipeline.PipelineRun{}, r.logger)

	// A run without a forge token reports the provider unavailable but does
	// not panic or fail.
	r.reportPipelineStatus(&pipeline.PipelineRun{
		RunID:        "r1",
		PipelineName: "ci",
		State:        pipeline.RunSucceeded,
		RepoURL:      "https://github.com/acme/repo.git",
		CommitSHA:    "abc",
	}, r.logger)
	r.reportCheck(context.Background(), r.logger, "https://github.com/acme/repo.git", "abc", "check",
		workspacepr.CheckStateSuccess, "desc", "")

	// Cleanup of an unknown run is tolerated.
	r.onPipelineRunFinished(&pipeline.PipelineRun{RunID: "unknown"}, r.logger)
}

// --- pipeline watchers ---------------------------------------------------

func TestTierAPipelineWatchers(t *testing.T) {
	r := NewRouter(DefaultRouterConfig(), nil)
	defer r.Close()
	r.initPipeline(r.logger)

	go r.watchPipelinesFromKVS(r.logger)
	go r.watchPipelineResults(r.logger)

	// Give the watchers a moment to subscribe.
	time.Sleep(20 * time.Millisecond)

	// Register a valid pipeline through a change event.
	r.publishGuardianLogicalChange(&pb.GuardianChangeEvent{
		Type:          pb.ChangeType_ADDED,
		LogicalPath:   "/.pipelines/live.yml",
		InlineContent: []byte(tierAPipelineYAML),
	})
	// Events without content and invalid configs are skipped.
	r.publishGuardianLogicalChange(&pb.GuardianChangeEvent{
		Type:        pb.ChangeType_MODIFIED,
		LogicalPath: "/.pipelines/empty.yml",
	})
	r.publishGuardianLogicalChange(&pb.GuardianChangeEvent{
		Type:          pb.ChangeType_MODIFIED,
		LogicalPath:   "/.pipelines/bad.yml",
		InlineContent: []byte("not: a pipeline"),
	})
	// Deleting an unknown pipeline unregisters it.
	r.publishGuardianLogicalChange(&pb.GuardianChangeEvent{
		Type:        pb.ChangeType_DELETED,
		LogicalPath: "/.pipelines/gone.yml",
	})

	// An inline task result is dispatched to the orchestrator.
	r.publishGuardianLogicalChange(&pb.GuardianChangeEvent{
		Type:          pb.ChangeType_ADDED,
		LogicalPath:   "/.queues/pipeline/run-1/.results/build.json",
		InlineContent: []byte(`{"run_id":"run-1","job_name":"build","state":"succeeded"}`),
	})
	time.Sleep(50 * time.Millisecond)

	if _, ok := r.pipelineOrchestrator.PipelineConfigs()["server-ci"]; !ok {
		t.Fatal("expected the live pipeline config to be registered")
	}
}
