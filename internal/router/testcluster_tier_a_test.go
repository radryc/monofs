package router

// Shared fake cluster used by the *_tier_a_test.go files. It starts real
// in-process gRPC servers on loopback so the router's normal dial paths are
// exercised (unlike bufconn, which needs a custom dialer the router does not
// use for node connections).

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/fetcher"
	"github.com/radryc/monofs/internal/sharding"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// tierAFakeNode is a minimal MonoFS storage node used by Tier A coverage
// tests. Behaviour is configured through the exported-to-package fields
// before start.
type tierAFakeNode struct {
	pb.UnimplementedMonoFSServer

	id string

	mu sync.Mutex

	// repos maps storageID -> repository record returned by ListRepositories.
	repos map[string]*pb.RepositoryRecord
	// files maps storageID -> file paths returned by StreamRepositoryFiles.
	files map[string][]string
	// onboarded is the GetOnboardingStatus map (missing key = not onboarded).
	onboarded map[string]bool

	// call recording
	registerRequests []*pb.RegisterRepositoryRequest
	ingestBatches    []*pb.IngestFileBatchRequest
	replicaBatches   []*pb.IngestReplicaBatchRequest
	syncRequests     []*pb.SyncMetadataFromNodeRequest
	deletedFiles     []*pb.DeleteFileRequest
	deletedRepos     []string
	deletedDirs      []string
	markedOnboarded  []string
	clearedFailover  []string
	indexRebuilds    int
	nodeInfoCalls    int
	lookupCalls      int
	attrCalls        int
	querySQLCalls    int
	seriesCalls      int

	// failure injection, keyed by RPC short name ("ListRepositories", ...).
	fail map[string]error

	// info is returned by GetNodeInfo (nil = defaults derived from id).
	info *pb.NodeInfoResponse

	// blockStreams makes StreamQuery* open and then wait for cancellation
	// without sending records (telemetry straggler tests).
	blockStreams bool

	// syncPartial makes SyncMetadataFromNode report success with zero synced.
	syncPartial bool
	// deleteSuccessFalse makes DeleteFile return Success=false.
	deleteSuccessFalse bool

	// lookup/attrs/aggregateJSON configure native-namespace and aggregation
	// RPC responses.
	lookup           map[string]*pb.LookupResponse
	attrs            map[string]*pb.GetAttrResponse
	lookupFailUntil  int
	lookupFoundAfter int
	attrFailUntil    int
	attrFoundAfter   int
	aggregateJSON    string
	ledgerResponse   *pb.QueryLedgerResponse
	ledgerAppends    int
	ledgerAppendFail bool
	readContent      map[string][]byte
	dirEntries       map[string][]*pb.DirEntry

	// streamHook allows customising StreamQuery* responses.
	streamHook func(method string, send func(*pb.QueryResultItem) error) error

	server   *grpc.Server
	listener net.Listener
	addr     string
}

func newTierAFakeNode(id string) *tierAFakeNode {
	return &tierAFakeNode{
		id:          id,
		repos:       make(map[string]*pb.RepositoryRecord),
		files:       make(map[string][]string),
		onboarded:   make(map[string]bool),
		fail:        make(map[string]error),
		lookup:      make(map[string]*pb.LookupResponse),
		attrs:       make(map[string]*pb.GetAttrResponse),
		readContent: make(map[string][]byte),
		dirEntries:  make(map[string][]*pb.DirEntry),
	}
}

func (n *tierAFakeNode) setRepo(storageID, displayPath, source string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.repos[storageID] = &pb.RepositoryRecord{
		StorageId:   storageID,
		DisplayPath: displayPath,
		Source:      source,
		Ref:         "main",
		CommitHash:  "deadbeef",
	}
}

func (n *tierAFakeNode) setFiles(storageID string, paths ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(paths) == 0 {
		n.files[storageID] = nil
		return
	}
	n.files[storageID] = append([]string(nil), paths...)
}

func (n *tierAFakeNode) failWith(method string, err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fail[method] = err
}

func (n *tierAFakeNode) errFor(method string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.fail[method]
}

func (n *tierAFakeNode) start(t *testing.T) *tierAFakeNode {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for node %s: %v", n.id, err)
	}
	server := grpc.NewServer()
	pb.RegisterMonoFSServer(server, n)
	go func() { _ = server.Serve(listener) }()
	n.server = server
	n.listener = listener
	n.addr = listener.Addr().String()
	return n
}

func (n *tierAFakeNode) close() {
	if n.server != nil {
		n.server.Stop()
	}
}

func (n *tierAFakeNode) dial(t *testing.T) (pb.MonoFSClient, *grpc.ClientConn) {
	t.Helper()
	conn, err := grpc.NewClient(n.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64*1024*1024)),
	)
	if err != nil {
		t.Fatalf("dial node %s: %v", n.id, err)
	}
	return pb.NewMonoFSClient(conn), conn
}

// --- RPC implementations -------------------------------------------------

func (n *tierAFakeNode) GetNodeInfo(context.Context, *pb.NodeInfoRequest) (*pb.NodeInfoResponse, error) {
	if err := n.errFor("GetNodeInfo"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.nodeInfoCalls++
	info := n.info
	if info == nil {
		info = &pb.NodeInfoResponse{NodeId: n.id, Address: n.addr, TotalFiles: 10}
	}
	cloned, _ := proto.Clone(info).(*pb.NodeInfoResponse)
	n.mu.Unlock()
	return cloned, nil
}

func (n *tierAFakeNode) ListRepositories(_ context.Context, req *pb.ListRepositoriesRequest) (*pb.ListRepositoriesResponse, error) {
	if err := n.errFor("ListRepositories"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	resp := &pb.ListRepositoriesResponse{}
	ids := make([]string, 0, len(n.repos))
	for id := range n.repos {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !strings.HasPrefix(id, req.GetPrefix()) {
			continue
		}
		resp.Repositories = append(resp.Repositories, proto.Clone(n.repos[id]).(*pb.RepositoryRecord))
	}
	return resp, nil
}

func (n *tierAFakeNode) GetRepositoryInfo(_ context.Context, req *pb.GetRepositoryInfoRequest) (*pb.GetRepositoryInfoResponse, error) {
	if err := n.errFor("GetRepositoryInfo"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	record := n.repos[req.GetStorageId()]
	if record == nil {
		return nil, status.Error(codes.NotFound, "repository not found")
	}
	return &pb.GetRepositoryInfoResponse{
		StorageId:   record.GetStorageId(),
		DisplayPath: record.GetDisplayPath(),
		Source:      record.GetSource(),
		Ref:         record.GetRef(),
		CommitHash:  record.GetCommitHash(),
	}, nil
}

func (n *tierAFakeNode) StreamRepositoryFiles(req *pb.GetRepositoryFilesRequest, stream grpc.ServerStreamingServer[pb.RepositoryFileItem]) error {
	if err := n.errFor("StreamRepositoryFiles"); err != nil {
		return err
	}
	n.mu.Lock()
	paths := append([]string(nil), n.files[req.GetStorageId()]...)
	n.mu.Unlock()
	for _, path := range paths {
		if err := stream.Send(&pb.RepositoryFileItem{FilePath: path}); err != nil {
			return err
		}
	}
	return nil
}

func (n *tierAFakeNode) RegisterRepository(_ context.Context, req *pb.RegisterRepositoryRequest) (*pb.RegisterRepositoryResponse, error) {
	if err := n.errFor("RegisterRepository"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.registerRequests = append(n.registerRequests, req)
	if n.repos[req.GetStorageId()] == nil {
		n.repos[req.GetStorageId()] = &pb.RepositoryRecord{
			StorageId:   req.GetStorageId(),
			DisplayPath: req.GetDisplayPath(),
			Source:      req.GetSource(),
		}
	}
	return &pb.RegisterRepositoryResponse{Success: true, Message: "registered"}, nil
}

func (n *tierAFakeNode) IngestFileBatch(_ context.Context, req *pb.IngestFileBatchRequest) (*pb.IngestFileBatchResponse, error) {
	if err := n.errFor("IngestFileBatch"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.ingestBatches = append(n.ingestBatches, req)
	n.mu.Unlock()
	return &pb.IngestFileBatchResponse{Success: true, FilesIngested: int64(len(req.GetFiles()))}, nil
}

func (n *tierAFakeNode) IngestReplicaBatch(_ context.Context, req *pb.IngestReplicaBatchRequest) (*pb.IngestReplicaBatchResponse, error) {
	if err := n.errFor("IngestReplicaBatch"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.replicaBatches = append(n.replicaBatches, req)
	n.mu.Unlock()
	return &pb.IngestReplicaBatchResponse{Success: true, FilesReplicated: int64(len(req.GetFiles()))}, nil
}

func (n *tierAFakeNode) SyncMetadataFromNode(_ context.Context, req *pb.SyncMetadataFromNodeRequest) (*pb.SyncMetadataFromNodeResponse, error) {
	if err := n.errFor("SyncMetadataFromNode"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.syncRequests = append(n.syncRequests, req)
	partial := n.syncPartial
	n.mu.Unlock()
	if partial {
		return &pb.SyncMetadataFromNodeResponse{Success: true, FilesSynced: 0}, nil
	}
	return &pb.SyncMetadataFromNodeResponse{Success: true, FilesSynced: int64(len(req.GetFiles()))}, nil
}

func (n *tierAFakeNode) MarkRepositoryOnboarded(_ context.Context, req *pb.MarkRepositoryOnboardedRequest) (*pb.MarkRepositoryOnboardedResponse, error) {
	if err := n.errFor("MarkRepositoryOnboarded"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.markedOnboarded = append(n.markedOnboarded, req.GetStorageId())
	n.mu.Unlock()
	return &pb.MarkRepositoryOnboardedResponse{Success: true}, nil
}

func (n *tierAFakeNode) GetOnboardingStatus(context.Context, *pb.OnboardingStatusRequest) (*pb.OnboardingStatusResponse, error) {
	if err := n.errFor("GetOnboardingStatus"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	resp := &pb.OnboardingStatusResponse{Repositories: make(map[string]bool, len(n.onboarded))}
	for k, v := range n.onboarded {
		resp.Repositories[k] = v
	}
	return resp, nil
}

func (n *tierAFakeNode) DeleteFile(_ context.Context, req *pb.DeleteFileRequest) (*pb.DeleteFileResponse, error) {
	if err := n.errFor("DeleteFile"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.deletedFiles = append(n.deletedFiles, req)
	successFalse := n.deleteSuccessFalse
	n.mu.Unlock()
	if successFalse {
		return &pb.DeleteFileResponse{Success: false, Message: "no such file"}, nil
	}
	return &pb.DeleteFileResponse{Success: true}, nil
}

func (n *tierAFakeNode) ClearFailoverCache(_ context.Context, req *pb.ClearFailoverCacheRequest) (*pb.ClearFailoverCacheResponse, error) {
	if err := n.errFor("ClearFailoverCache"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.clearedFailover = append(n.clearedFailover, req.GetRecoveredNodeId())
	n.mu.Unlock()
	return &pb.ClearFailoverCacheResponse{Success: true}, nil
}

func (n *tierAFakeNode) BuildDirectoryIndexes(context.Context, *pb.BuildDirectoryIndexesRequest) (*pb.BuildDirectoryIndexesResponse, error) {
	if err := n.errFor("BuildDirectoryIndexes"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.indexRebuilds++
	n.mu.Unlock()
	return &pb.BuildDirectoryIndexesResponse{Success: true, DirectoriesIndexed: 3}, nil
}

func (n *tierAFakeNode) QueryDuckDBSQL(_ context.Context, _ *pb.QueryDuckDBSQLRequest) (*pb.QueryDuckDBSQLResponse, error) {
	if err := n.errFor("QueryDuckDBSQL"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.querySQLCalls++
	n.mu.Unlock()
	return &pb.QueryDuckDBSQLResponse{ResultsJson: fmt.Sprintf(`{"node":%q}`, n.id)}, nil
}

func (n *tierAFakeNode) StreamMetricSeries(_ *pb.QueryMetricsRequest, stream grpc.ServerStreamingServer[pb.MetricSeriesItem]) error {
	if err := n.errFor("StreamMetricSeries"); err != nil {
		return err
	}
	n.mu.Lock()
	n.seriesCalls++
	n.mu.Unlock()
	return stream.Send(&pb.MetricSeriesItem{MetricName: n.id + "-series"})
}

func (n *tierAFakeNode) streamItems(method string, send func(*pb.QueryResultItem) error) error {
	if err := n.errFor(method); err != nil {
		return err
	}
	if n.streamHook != nil {
		return n.streamHook(method, send)
	}
	item := &pb.QueryResultItem{ItemJson: []byte(fmt.Sprintf(`{"node":%q,"timestamp":"2026-01-01T00:00:00Z"}`, n.id))}
	return send(item)
}

func (n *tierAFakeNode) StreamQueryLogs(_ *pb.QueryLogsRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	n.mu.Lock()
	block := n.blockStreams
	n.mu.Unlock()
	if block {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	return n.streamItems("StreamQueryLogs", stream.Send)
}

func (n *tierAFakeNode) StreamQueryMetrics(_ *pb.QueryMetricsRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	return n.streamItems("StreamQueryMetrics", stream.Send)
}

func (n *tierAFakeNode) StreamQueryTraces(_ *pb.QueryTracesRequest, stream grpc.ServerStreamingServer[pb.QueryResultItem]) error {
	return n.streamItems("StreamQueryTraces", stream.Send)
}

func (n *tierAFakeNode) QueryLogs(context.Context, *pb.QueryLogsRequest) (*pb.QueryLogsResponse, error) {
	if err := n.errFor("QueryLogs"); err != nil {
		return nil, err
	}
	return &pb.QueryLogsResponse{ResultsJson: []byte(fmt.Sprintf(`[{"node":%q}]`, n.id))}, nil
}

func (n *tierAFakeNode) QueryMetrics(context.Context, *pb.QueryMetricsRequest) (*pb.QueryMetricsResponse, error) {
	if err := n.errFor("QueryMetrics"); err != nil {
		return nil, err
	}
	return &pb.QueryMetricsResponse{ResultsJson: []byte(fmt.Sprintf(`[{"node":%q}]`, n.id))}, nil
}

func (n *tierAFakeNode) QueryTraces(context.Context, *pb.QueryTracesRequest) (*pb.QueryTracesResponse, error) {
	if err := n.errFor("QueryTraces"); err != nil {
		return nil, err
	}
	return &pb.QueryTracesResponse{ResultsJson: []byte(fmt.Sprintf(`[{"node":%q}]`, n.id))}, nil
}

func (n *tierAFakeNode) IngestLogs(context.Context, *pb.IngestLogsRequest) (*pb.IngestLogsResponse, error) {
	return &pb.IngestLogsResponse{Ok: true}, nil
}

func (n *tierAFakeNode) IngestMetrics(context.Context, *pb.IngestMetricsRequest) (*pb.IngestMetricsResponse, error) {
	return &pb.IngestMetricsResponse{Ok: true}, nil
}

func (n *tierAFakeNode) IngestTraces(context.Context, *pb.IngestTracesRequest) (*pb.IngestTracesResponse, error) {
	return &pb.IngestTracesResponse{Ok: true}, nil
}

// --- harness helpers -----------------------------------------------------

// newTierANodeRouter builds a router wired to the supplied fake nodes. Each
// node is registered as a healthy, active node with a live gRPC client.
func newTierANodeRouter(t *testing.T, cfg RouterConfig, nodes ...*tierAFakeNode) (*Router, map[string]*tierAFakeNode, func()) {
	t.Helper()
	r := NewRouter(cfg, slog.New(slog.DiscardHandler))
	for _, node := range nodes {
		client, conn := node.dial(t)
		r.nodes[node.id] = &nodeState{
			info: &pb.NodeInfo{
				NodeId:  node.id,
				Address: node.addr,
				Healthy: true,
				Weight:  1,
			},
			lastSeen:       time.Now(),
			conn:           conn,
			client:         client,
			status:         NodeActive,
			backingUpNodes: []string{},
		}
	}
	byID := make(map[string]*tierAFakeNode, len(nodes))
	for _, node := range nodes {
		byID[node.id] = node
	}
	cleanup := func() {
		_ = r.Close()
		for _, node := range nodes {
			node.close()
		}
	}
	return r, byID, cleanup
}

func startTierANodes(t *testing.T, ids ...string) []*tierAFakeNode {
	t.Helper()
	nodes := make([]*tierAFakeNode, 0, len(ids))
	for _, id := range ids {
		nodes = append(nodes, newTierAFakeNode(id).start(t))
	}
	return nodes
}

func tierAStorageID(displayPath string) string {
	return sharding.GenerateStorageID(displayPath)
}

// --- fake fetcher --------------------------------------------------------

// tierAFakeFetcher implements both the BlobFetcher and RepoSyncWorker services
// so a real fetcher.Client can be pointed at it.
type tierAFakeFetcher struct {
	pb.UnimplementedBlobFetcherServer
	pb.UnimplementedRepoSyncWorkerServer

	mu       sync.Mutex
	archives [][]byte
	probes   []*pb.RepoSyncProgress
	publish  []*pb.RepoSyncProgress
	commit   []*pb.RepoSyncProgress

	probeErr   error
	archiveErr error
	statsErr   error
	stageErr   error
	publishErr error
	commitErr  error

	server   *grpc.Server
	listener net.Listener
	addr     string
}

func newTierAFakeFetcher(t *testing.T) *tierAFakeFetcher {
	t.Helper()
	f := &tierAFakeFetcher{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for fetcher: %v", err)
	}
	server := grpc.NewServer()
	pb.RegisterBlobFetcherServer(server, f)
	pb.RegisterRepoSyncWorkerServer(server, f)
	go func() { _ = server.Serve(listener) }()
	f.server = server
	f.listener = listener
	f.addr = listener.Addr().String()
	return f
}

func (f *tierAFakeFetcher) close() {
	if f.server != nil {
		f.server.Stop()
	}
}

func (f *tierAFakeFetcher) GetStats(context.Context, *pb.FetcherStatsRequest) (*pb.FetcherStatsResponse, error) {
	f.mu.Lock()
	err := f.statsErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &pb.FetcherStatsResponse{FetcherId: "fake", UptimeSeconds: 1}, nil
}

func (f *tierAFakeFetcher) StoreArchive(stream grpc.ClientStreamingServer[pb.StoreArchiveChunk, pb.StoreArchiveResponse]) error {
	var data []byte
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		data = append(data, chunk.GetData()...)
	}
	f.mu.Lock()
	f.archives = append(f.archives, data)
	err := f.archiveErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return stream.SendAndClose(&pb.StoreArchiveResponse{Success: true, TotalBytes: int64(len(data)), FilesIndexed: 1})
}

func (f *tierAFakeFetcher) ProbeWorkspaceRefresh(_ *pb.ProbeWorkspaceRefreshRequest, stream grpc.ServerStreamingServer[pb.RepoSyncProgress]) error {
	f.mu.Lock()
	err := f.probeErr
	results := append([]*pb.RepoSyncProgress(nil), f.probes...)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	for _, result := range results {
		if err := stream.Send(result); err != nil {
			return err
		}
	}
	return nil
}

func (f *tierAFakeFetcher) StartWorkspacePublish(_ *pb.StartWorkspacePublishRequest, stream grpc.ServerStreamingServer[pb.RepoSyncProgress]) error {
	f.mu.Lock()
	results := append([]*pb.RepoSyncProgress(nil), f.publish...)
	err := f.publishErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	for _, result := range results {
		if err := stream.Send(result); err != nil {
			return err
		}
	}
	return nil
}

func (f *tierAFakeFetcher) StartWorkspaceCommitPush(_ *pb.StartWorkspaceCommitPushRequest, stream grpc.ServerStreamingServer[pb.RepoSyncProgress]) error {
	f.mu.Lock()
	results := append([]*pb.RepoSyncProgress(nil), f.commit...)
	err := f.commitErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	for _, result := range results {
		if err := stream.Send(result); err != nil {
			return err
		}
	}
	return nil
}

func (f *tierAFakeFetcher) StageWorkspaceBundle(stream grpc.ClientStreamingServer[pb.WorkspaceBundleChunk, pb.StageWorkspaceBundleResponse]) error {
	f.mu.Lock()
	stageErr := f.stageErr
	f.mu.Unlock()
	var size int64
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		size += int64(len(chunk.GetData()))
	}
	if stageErr != nil {
		return stageErr
	}
	return stream.SendAndClose(&pb.StageWorkspaceBundleResponse{BundleId: "bundle-1", WorkspaceId: "ws-1", BytesReceived: size})
}

func (f *tierAFakeFetcher) StageWorkspaceCommitBundle(stream grpc.ClientStreamingServer[pb.WorkspaceBundleChunk, pb.StageWorkspaceBundleResponse]) error {
	return f.StageWorkspaceBundle(stream)
}

func (f *tierAFakeFetcher) DiscardWorkspaceBundle(context.Context, *pb.DiscardWorkspaceBundleRequest) (*pb.DiscardWorkspaceBundleResponse, error) {
	return &pb.DiscardWorkspaceBundleResponse{Success: true}, nil
}

func (f *tierAFakeFetcher) GetSyncWorkerStats(context.Context, *pb.SyncWorkerStatsRequest) (*pb.SyncWorkerStatsResponse, error) {
	return &pb.SyncWorkerStatsResponse{}, nil
}

// attachTierAFetcher builds a real fetcher.Client against the fake and installs
// it on the router.
func attachTierAFetcher(t *testing.T, r *Router, f *tierAFakeFetcher) *fetcher.Client {
	t.Helper()
	cfg := fetcher.DefaultClientConfig()
	cfg.FetcherAddresses = []string{f.addr}
	cfg.Transport = r.config.Transport
	client, err := fetcher.NewClient(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("fetcher.NewClient: %v", err)
	}
	r.swapFetcherClient(client)
	t.Cleanup(func() { r.swapFetcherClient(nil); client.Close() })
	return client
}

func (n *tierAFakeNode) DeleteRepository(_ context.Context, req *pb.DeleteRepositoryOnNodeRequest) (*pb.DeleteRepositoryOnNodeResponse, error) {
	if err := n.errFor("DeleteRepository"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.deletedRepos = append(n.deletedRepos, req.GetStorageId())
	successFalse := n.deleteSuccessFalse
	n.mu.Unlock()
	if successFalse {
		return &pb.DeleteRepositoryOnNodeResponse{Success: false, Message: "delete failed"}, nil
	}
	return &pb.DeleteRepositoryOnNodeResponse{Success: true, FilesDeleted: 4, DirsDeleted: 2}, nil
}

func (n *tierAFakeNode) DeleteDirectoryRecursive(_ context.Context, req *pb.DeleteDirectoryRecursiveRequest) (*pb.DeleteDirectoryRecursiveResponse, error) {
	if err := n.errFor("DeleteDirectoryRecursive"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.deletedDirs = append(n.deletedDirs, req.GetDirPath())
	successFalse := n.deleteSuccessFalse
	n.mu.Unlock()
	if successFalse {
		return &pb.DeleteDirectoryRecursiveResponse{Success: false, Message: "delete failed"}, nil
	}
	return &pb.DeleteDirectoryRecursiveResponse{Success: true, FilesDeleted: 3, DirsDeleted: 1}, nil
}

// Lookup and GetAttr are configurable so native namespace tests can exercise
// authoritative fallback across replicas.
func (n *tierAFakeNode) Lookup(_ context.Context, req *pb.LookupRequest) (*pb.LookupResponse, error) {
	if err := n.errFor("Lookup"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.lookupCalls++
	calls := n.lookupCalls
	failUntil := n.lookupFailUntil
	foundAfter := n.lookupFoundAfter
	resp := n.lookup[req.GetParentPath()]
	n.mu.Unlock()
	if failUntil > 0 && calls <= failUntil {
		return nil, status.Error(codes.Unavailable, "lookup unavailable")
	}
	if resp != nil && (foundAfter == 0 || calls >= foundAfter) {
		cloned, _ := proto.Clone(resp).(*pb.LookupResponse)
		return cloned, nil
	}
	return &pb.LookupResponse{Found: false}, nil
}

func (n *tierAFakeNode) GetAttr(_ context.Context, req *pb.GetAttrRequest) (*pb.GetAttrResponse, error) {
	if err := n.errFor("GetAttr"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.attrCalls++
	calls := n.attrCalls
	failUntil := n.attrFailUntil
	foundAfter := n.attrFoundAfter
	resp := n.attrs[req.GetPath()]
	n.mu.Unlock()
	if failUntil > 0 && calls <= failUntil {
		return nil, status.Error(codes.Unavailable, "getattr unavailable")
	}
	if resp != nil && (foundAfter == 0 || calls >= foundAfter) {
		cloned, _ := proto.Clone(resp).(*pb.GetAttrResponse)
		return cloned, nil
	}
	return &pb.GetAttrResponse{Found: false}, nil
}

func (n *tierAFakeNode) AggregateTelemetry(context.Context, *pb.AggregateTelemetryRequest) (*pb.AggregateTelemetryResponse, error) {
	if err := n.errFor("AggregateTelemetry"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	rows := n.aggregateJSON
	n.mu.Unlock()
	return &pb.AggregateTelemetryResponse{RowsJson: []byte(rows)}, nil
}

func (n *tierAFakeNode) Read(req *pb.ReadRequest, stream grpc.ServerStreamingServer[pb.DataChunk]) error {
	if err := n.errFor("Read"); err != nil {
		return err
	}
	n.mu.Lock()
	content, ok := n.readContent[req.GetPath()]
	n.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "file not found")
	}
	offset := req.GetOffset()
	if offset > int64(len(content)) {
		return nil
	}
	content = content[offset:]
	if size := req.GetSize(); size > 0 && size < int64(len(content)) {
		content = content[:size]
	}
	return stream.Send(&pb.DataChunk{Data: append([]byte(nil), content...), Offset: offset})
}

func (n *tierAFakeNode) ReadDir(req *pb.ReadDirRequest, stream grpc.ServerStreamingServer[pb.DirEntry]) error {
	if err := n.errFor("ReadDir"); err != nil {
		return err
	}
	n.mu.Lock()
	entries := append([]*pb.DirEntry(nil), n.dirEntries[req.GetPath()]...)
	n.mu.Unlock()
	for _, entry := range entries {
		if err := stream.Send(entry); err != nil {
			return err
		}
	}
	return nil
}

func (n *tierAFakeNode) QueryLedger(context.Context, *pb.QueryLedgerRequest) (*pb.QueryLedgerResponse, error) {
	if err := n.errFor("QueryLedger"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	resp := n.ledgerResponse
	n.mu.Unlock()
	if resp == nil {
		return &pb.QueryLedgerResponse{}, nil
	}
	cloned, _ := proto.Clone(resp).(*pb.QueryLedgerResponse)
	return cloned, nil
}

func (n *tierAFakeNode) AppendLedgerEntries(context.Context, *pb.AppendLedgerEntriesRequest) (*pb.AppendLedgerEntriesResponse, error) {
	if err := n.errFor("AppendLedgerEntries"); err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.ledgerAppends++
	success := !n.ledgerAppendFail
	n.mu.Unlock()
	return &pb.AppendLedgerEntriesResponse{Success: success}, nil
}

// grpcServerStreamingItem aliases the generated client stream type used by the
// query fan-out so tests can inject fake streams.
type grpcServerStreamingItem = grpc.ServerStreamingClient[pb.QueryResultItem]

func shardingNode(id string) []sharding.Node {
	return []sharding.Node{{ID: id, Address: id + ":9000", Weight: 1, Healthy: true}}
}
