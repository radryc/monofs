package ingestclient

import (
	"context"
	"net"
	"strings"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestNormalizeRepoID(t *testing.T) {
	cases := map[string]string{
		"https://github.com/acme/repo.git":   "github.com/acme/repo",
		"https://github.com/acme/repo":       "github.com/acme/repo",
		"git@github.com:acme/repo.git":       "github.com/acme/repo",
		"ssh://git@github.com/acme/repo.git": "github.com/acme/repo",
		"github.com/acme/repo":               "github.com/acme/repo",
	}
	for in, want := range cases {
		if got := NormalizeRepoID(in); got != want {
			t.Errorf("NormalizeRepoID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseGitSource(t *testing.T) {
	src, ref, err := ParseGitSource("https://github.com/acme/repo", "")
	if err != nil || src != "https://github.com/acme/repo.git" || ref != "main" {
		t.Fatalf("ParseGitSource basic = %q, %q, %v", src, ref, err)
	}
	src, ref, err = ParseGitSource("https://github.com/acme/repo/tree/feature/x", "")
	if err != nil || src != "https://github.com/acme/repo.git" || ref != "feature/x" {
		t.Fatalf("ParseGitSource tree = %q, %q, %v", src, ref, err)
	}
	src, ref, err = ParseGitSource("https://github.com/acme/repo", "release/1")
	if err != nil || src != "https://github.com/acme/repo.git" || ref != "release/1" {
		t.Fatalf("ParseGitSource explicit ref = %q, %q, %v", src, ref, err)
	}
	if _, _, err := ParseGitSource("ftp://example.com/a/b", ""); err == nil {
		t.Fatal("expected unsupported scheme error")
	}
}

type fakeRouterServer struct {
	pb.UnimplementedMonoFSRouterServer
	requests []*pb.IngestRequest
	tokens   []string
	fail     bool
}

func (s *fakeRouterServer) IngestRepository(req *pb.IngestRequest, stream pb.MonoFSRouter_IngestRepositoryServer) error {
	s.requests = append(s.requests, req)
	if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			s.tokens = append(s.tokens, vals[0])
		}
	}
	_ = stream.Send(&pb.IngestProgress{Stage: pb.IngestProgress_CLONING, Message: "cloning"})
	_ = stream.Send(&pb.IngestProgress{Stage: pb.IngestProgress_INGESTING, FilesProcessed: 100, CurrentFile: "a.go"})
	if s.fail {
		_ = stream.Send(&pb.IngestProgress{Stage: pb.IngestProgress_FAILED, Message: "denied by policy"})
		return nil
	}
	_ = stream.Send(&pb.IngestProgress{Stage: pb.IngestProgress_COMPLETED, Message: "done", FilesProcessed: 100, Success: true})
	return nil
}

func startFakeRouter(t *testing.T, srv *fakeRouterServer) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	pb.RegisterMonoFSRouterServer(s, srv)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() {
		s.Stop()
		ln.Close()
	})
	return ln.Addr().String()
}

func TestIngestStreamsProgressAndAuth(t *testing.T) {
	srv := &fakeRouterServer{}
	addr := startFakeRouter(t, srv)
	var out strings.Builder
	res, err := Ingest(context.Background(), Options{
		Router:      addr,
		Source:      "https://github.com/acme/repo.git",
		Ref:         "main",
		TokenSource: func(context.Context) (string, error) { return "tok-1", nil },
		ClientID:    "client-1",
		Out:         &out,
	})
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if res.FilesCount != 100 {
		t.Fatalf("FilesCount = %d, want 100", res.FilesCount)
	}
	if len(srv.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(srv.requests))
	}
	req := srv.requests[0]
	if req.Source != "https://github.com/acme/repo.git" || req.Ref != "main" || req.IngestionType != pb.IngestionType_INGESTION_GIT {
		t.Fatalf("request = %+v", req)
	}
	if len(srv.tokens) != 1 || srv.tokens[0] != "Bearer tok-1" {
		t.Fatalf("authorization metadata = %+v", srv.tokens)
	}
	if !strings.Contains(out.String(), "cloning") || !strings.Contains(out.String(), "ingesting: 100 files processed") {
		t.Fatalf("progress output = %q", out.String())
	}
}

func TestIngestFailureReturnsError(t *testing.T) {
	srv := &fakeRouterServer{fail: true}
	addr := startFakeRouter(t, srv)
	_, err := Ingest(context.Background(), Options{Router: addr, Source: "https://github.com/acme/repo.git"})
	if err == nil || !strings.Contains(err.Error(), "denied by policy") {
		t.Fatalf("err = %v, want policy error", err)
	}
}
