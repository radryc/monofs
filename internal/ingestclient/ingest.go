// Package ingestclient wraps the router's streaming IngestRepository RPC for
// command-line callers such as keg clone.
package ingestclient

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
)

// Options configures one repository ingestion.
type Options struct {
	Router      string
	Source      string // Git URL (or local path/S3 depending on IngestionType)
	Ref         string
	SourceID    string
	Ingestion   string // git, file, s3 (default git)
	FetchType   string // blob (default) or git
	Replicate   bool
	ClientID    string
	Token       string
	TokenSource func(ctx context.Context) (string, error)
	Out         io.Writer
	Timeout     time.Duration
}

// Result summarizes a successful ingestion.
type Result struct {
	Source      string
	Ref         string
	FilesCount  int64
	DisplayPath string
}

// NormalizeRepoID mirrors the router's display-path normalization for Git
// sources, with an explicit SSH form handler.
func NormalizeRepoID(source string) string {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, "git@") {
		rest := strings.TrimPrefix(source, "git@")
		if idx := strings.IndexByte(rest, ':'); idx > 0 {
			host := rest[:idx]
			path := strings.Trim(rest[idx+1:], "/")
			path = strings.TrimSuffix(path, ".git")
			if path != "" {
				return host + "/" + path
			}
		}
	}
	u, err := url.Parse(source)
	if err == nil && u.Scheme != "" && u.Host != "" {
		host := u.Host
		path := strings.TrimPrefix(u.Path, "/")
		path = strings.TrimSuffix(path, ".git")
		if path != "" {
			return host + "/" + path
		}
		return host
	}
	if strings.Contains(source, "@") {
		return source
	}
	return strings.TrimSuffix(source, ".git")
}

// ParseGitSource converts a clone URL (including GitHub /tree/branch URLs)
// into the repo clone URL and branch ref.
func ParseGitSource(rawURL, requestedRef string) (source, ref string, err error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", "", fmt.Errorf("repository URL is required")
	}
	if strings.HasPrefix(rawURL, "git@") {
		ref = strings.TrimSpace(requestedRef)
		if ref == "" {
			ref = "main"
		}
		return rawURL, ref, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("invalid repository URL %q", rawURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ssh" {
		return "", "", fmt.Errorf("unsupported Git URL scheme %q (use https://, ssh://, or git@)", u.Scheme)
	}
	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segments) < 2 || segments[0] == "" || segments[1] == "" {
		return "", "", fmt.Errorf("invalid repository URL %q: expected host/owner/repo", rawURL)
	}
	owner := segments[0]
	repo := strings.TrimSuffix(segments[1], ".git")
	branch := strings.TrimSpace(requestedRef)
	// GitHub style /owner/repo/tree/<branch>
	if len(segments) >= 4 && segments[2] == "tree" {
		if branch == "" {
			branch = strings.Join(segments[3:], "/")
		}
	} else if len(segments) >= 5 && segments[2] == "-" && segments[3] == "tree" {
		// GitLab style /group/repo/-/tree/<branch>
		if branch == "" {
			branch = strings.Join(segments[4:], "/")
		}
	}
	if branch == "" {
		branch = "main"
	}
	source = fmt.Sprintf("%s://%s/%s/%s.git", u.Scheme, u.Host, owner, repo)
	return source, branch, nil
}

// Ingest calls IngestRepository and prints streaming progress to cfg.Out.
func Ingest(ctx context.Context, cfg Options) (*Result, error) {
	if strings.TrimSpace(cfg.Router) == "" {
		return nil, fmt.Errorf("router address is required")
	}
	if strings.TrimSpace(cfg.Source) == "" {
		return nil, fmt.Errorf("ingestion source is required")
	}
	out := cfg.Out
	if out == nil {
		out = io.Discard
	}
	ingType := strings.ToLower(strings.TrimSpace(cfg.Ingestion))
	if ingType == "" {
		ingType = "git"
	}
	fetchType := strings.ToLower(strings.TrimSpace(cfg.FetchType))
	if fetchType == "" {
		fetchType = "blob"
	}

	token := strings.TrimSpace(cfg.Token)
	if cfg.TokenSource != nil {
		t, err := cfg.TokenSource(ctx)
		if err != nil {
			return nil, fmt.Errorf("acquire bearer token: %w", err)
		}
		token = strings.TrimSpace(t)
	}
	if token == "" && cfg.TokenSource == nil {
		// Unauthenticated calls are allowed only on dev-disabled clusters; the
		// router will reject them if auth is enforced.
	}

	tr, err := transport.Load()
	if err != nil {
		return nil, fmt.Errorf("load transport config: %w", err)
	}
	dialOpt, err := tr.DialOption()
	if err != nil {
		return nil, fmt.Errorf("configure transport: %w", err)
	}
	conn, err := grpc.NewClient(cfg.Router,
		dialOpt,
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                1 * time.Minute,
			Timeout:             20 * time.Second,
			PermitWithoutStream: false,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("connect to router %s: %w", cfg.Router, err)
	}
	defer conn.Close()

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ingestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	mdPairs := make([]string, 0, 4)
	if strings.TrimSpace(cfg.ClientID) != "" {
		mdPairs = append(mdPairs, "x-client-id", strings.TrimSpace(cfg.ClientID))
	}
	if token != "" {
		mdPairs = append(mdPairs, "authorization", "Bearer "+token)
	}
	if len(mdPairs) > 0 {
		ingestCtx = metadata.NewOutgoingContext(ingestCtx, metadata.Pairs(mdPairs...))
	}

	client := pb.NewMonoFSRouterClient(conn)
	stream, err := client.IngestRepository(ingestCtx, &pb.IngestRequest{
		Source:          cfg.Source,
		Ref:             cfg.Ref,
		SourceId:        cfg.SourceID,
		IngestionType:   parseIngestionType(ingType),
		FetchType:       parseFetchType(fetchType),
		ReplicateData:   cfg.Replicate,
		IngestionConfig: map[string]string{},
		FetchConfig:     map[string]string{},
	})
	if err != nil {
		return nil, fmt.Errorf("start ingestion: %w", err)
	}

	res := &Result{Source: cfg.Source, Ref: cfg.Ref}
	lastStage := pb.IngestProgress_Stage(-1)
	var lastFiles int64
	completed := false
	for {
		progress, recvErr := stream.Recv()
		if recvErr == io.EOF {
			if !completed {
				return nil, fmt.Errorf("ingestion stream ended before completion")
			}
			break
		}
		if recvErr != nil {
			return nil, fmt.Errorf("ingestion stream: %w", recvErr)
		}
		if progress.Stage != lastStage {
			lastStage = progress.Stage
			msg := strings.TrimSpace(progress.Message)
			if msg == "" {
				msg = progress.Stage.String()
			}
			fmt.Fprintln(out, msg)
		}
		switch progress.Stage {
		case pb.IngestProgress_CLONING, pb.IngestProgress_REGISTERING:
		case pb.IngestProgress_INGESTING:
			if progress.FilesProcessed != lastFiles {
				lastFiles = progress.FilesProcessed
				if lastFiles > 0 && lastFiles%100 == 0 {
					fmt.Fprintf(out, "  ingesting: %d files processed\n", lastFiles)
				}
			}
		case pb.IngestProgress_COMPLETED:
			res.FilesCount = progress.FilesProcessed
			completed = true
			return res, nil
		case pb.IngestProgress_FAILED:
			msg := strings.TrimSpace(progress.Message)
			if msg == "" {
				msg = "ingestion failed"
			}
			return nil, fmt.Errorf("%s", msg)
		}
	}
	return res, nil
}

func parseIngestionType(s string) pb.IngestionType {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "file":
		return pb.IngestionType_INGESTION_FILE
	case "s3":
		return pb.IngestionType_INGESTION_S3
	default:
		return pb.IngestionType_INGESTION_GIT
	}
}

func parseFetchType(s string) pb.SourceType {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "git":
		return pb.SourceType_SOURCE_TYPE_GIT
	default:
		return pb.SourceType_SOURCE_TYPE_BLOB
	}
}

// FindWorkspaceRef matches a WorkspaceRef for the cloned repository by display
// path or source URL.
func FindWorkspaceRef(refs []WorkspaceRefView, expectedDisplay, rawURL, cleanSource string) *WorkspaceRefView {
	rawBase := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(rawURL), "/"), ".git")
	cleanBase := strings.TrimSuffix(strings.TrimSpace(cleanSource), ".git")
	for i := range refs {
		r := &refs[i]
		if expectedDisplay != "" && strings.Trim(r.DisplayPath, "/") == strings.Trim(expectedDisplay, "/") {
			return r
		}
		src := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(r.Source), "/"), ".git")
		if src != "" && (src == cleanBase || src == rawBase) {
			return r
		}
	}
	// Fallback: match by last two path segments (owner/repo).
	if expectedDisplay != "" {
		parts := strings.Split(strings.Trim(expectedDisplay, "/"), "/")
		if len(parts) >= 2 {
			tail := strings.Join(parts[len(parts)-2:], "/")
			for i := range refs {
				if strings.HasSuffix(strings.Trim(refs[i].DisplayPath, "/"), tail) {
					return &refs[i]
				}
			}
		}
	}
	return nil
}

// WorkspaceRefView is the minimal ref shape needed by clone.
type WorkspaceRefView struct {
	DisplayPath string
	Ref         string
	CommitHash  string
	Source      string
}
