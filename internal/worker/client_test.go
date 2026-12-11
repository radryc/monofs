package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"google.golang.org/grpc"
)

func TestQueuePaths(t *testing.T) {
	runID := "run-abc123"
	taskID := "task-xyz789"

	claimP := claimPath(runID, taskID)
	if claimP != "/.queues/pipeline/run-abc123/.claims/task-xyz789.json" {
		t.Errorf("claimPath = %q", claimP)
	}

	resultP := resultPath(runID, taskID)
	if resultP != "/.queues/pipeline/run-abc123/.results/task-xyz789.json" {
		t.Errorf("resultPath = %q", resultP)
	}

	prefix := queuePrefix(runID)
	if prefix != "/.queues/pipeline/run-abc123" {
		t.Errorf("queuePrefix = %q", prefix)
	}
}

func TestIsContextError(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"context canceled", true},
		{"context deadline exceeded", true},
		{"rpc error: context canceled", true},
		{"connection refused", false},
		{"EOF", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			var err error
			if tt.input != "" {
				err = simpleError(tt.input)
			}
			if got := isContextError(err); got != tt.want {
				t.Errorf("isContextError(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

type simpleError string

func (e simpleError) Error() string { return string(e) }

type fakeMonoFSRouter struct {
	pb.MonoFSRouterClient
	last *pb.UpsertGuardianPathsRequest
}

func (f *fakeMonoFSRouter) UpsertGuardianPaths(_ context.Context, req *pb.UpsertGuardianPathsRequest, _ ...grpc.CallOption) (*pb.UpsertGuardianPathsResponse, error) {
	f.last = req
	return &pb.UpsertGuardianPathsResponse{}, nil
}

func TestWriteHeartbeat(t *testing.T) {
	fake := &fakeMonoFSRouter{}
	client := &Client{
		router:   fake,
		workerID: "worker-1",
		token:    "token-1",
		logger:   slog.New(slog.DiscardHandler),
	}
	client.writeHeartbeat(context.Background(), "builder", time.Now().UTC())
	if fake.last == nil || len(fake.last.GetWrites()) != 1 {
		t.Fatalf("heartbeat write = %+v", fake.last)
	}
	if fake.last.GetGuardianToken() != "token-1" {
		t.Fatalf("guardian token = %q", fake.last.GetGuardianToken())
	}
	write := fake.last.GetWrites()[0]
	if write.GetLogicalPath() != "/.workers/worker-1.json" {
		t.Fatalf("path = %q", write.GetLogicalPath())
	}
	var heartbeat WorkerHeartbeat
	if err := json.Unmarshal(write.GetContent(), &heartbeat); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if heartbeat.ID != "worker-1" || heartbeat.Type != "builder" || heartbeat.LastSeen == "" {
		t.Fatalf("heartbeat = %+v", heartbeat)
	}
}
