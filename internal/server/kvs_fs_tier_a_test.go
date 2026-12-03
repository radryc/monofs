package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/radryc/kvs/pkg/kvsapi"
	pb "github.com/radryc/monofs/api/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeDataChunkServer struct {
	grpc.ServerStream
	ctx     context.Context
	chunks  []*pb.DataChunk
	sendErr error
}

func (s *fakeDataChunkServer) Send(chunk *pb.DataChunk) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.chunks = append(s.chunks, chunk)
	return nil
}
func (s *fakeDataChunkServer) Context() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

type fakeKVSStore struct {
	kvsapi.Store
	files     map[string][]byte
	dirs      map[string][]kvsapi.DirEntry
	statErr   error
	listErr   error
	readErr   error
	upsertErr error
	deleteErr error
	status    kvsapi.StoreStatus
	writes    []kvsapi.PathWrite
	deletes   []string
	closed    bool
}

func (s *fakeKVSStore) Stat(_ context.Context, logicalPath string) (kvsapi.FileInfo, error) {
	if s.statErr != nil {
		return kvsapi.FileInfo{}, s.statErr
	}
	if content, ok := s.files[logicalPath]; ok {
		return kvsapi.FileInfo{Path: logicalPath, Size: int64(len(content)), ModTime: time.Unix(100, 0)}, nil
	}
	return kvsapi.FileInfo{}, fs.ErrNotExist
}
func (s *fakeKVSStore) ListDir(_ context.Context, logicalDir string) ([]kvsapi.DirEntry, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	if entries, ok := s.dirs[logicalDir]; ok {
		return entries, nil
	}
	return nil, fs.ErrNotExist
}
func (s *fakeKVSStore) ReadFile(_ context.Context, logicalPath string) ([]byte, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	if content, ok := s.files[logicalPath]; ok {
		return content, nil
	}
	return nil, fs.ErrNotExist
}
func (s *fakeKVSStore) UpsertFiles(_ context.Context, batch kvsapi.MutationBatch) (kvsapi.BatchRevision, error) {
	if s.upsertErr != nil {
		return kvsapi.BatchRevision{}, s.upsertErr
	}
	s.writes = append(s.writes, batch.Writes...)
	return kvsapi.BatchRevision{}, nil
}
func (s *fakeKVSStore) DeletePaths(_ context.Context, batch kvsapi.DeleteBatch) (kvsapi.BatchRevision, error) {
	if s.deleteErr != nil {
		return kvsapi.BatchRevision{}, s.deleteErr
	}
	for _, del := range batch.Deletes {
		s.deletes = append(s.deletes, del.LogicalPath)
	}
	return kvsapi.BatchRevision{}, nil
}
func (s *fakeKVSStore) Status() kvsapi.StoreStatus { return s.status }
func (s *fakeKVSStore) Close() error {
	s.closed = true
	return nil
}

func newKVSTestServer(t *testing.T, store *fakeKVSStore) *Server {
	t.Helper()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "s-kvs", "kvs/product", "source", "", "kvs")
	server.SetKVSStore(store)
	return server
}

func TestKVSPathResolutionTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := &fakeKVSStore{
		files: map[string][]byte{"/kvs/product/file.txt": []byte("hello")},
		dirs:  map[string][]kvsapi.DirEntry{"/kvs/product/dir": {{Name: "child"}}},
	}
	server := newKVSTestServer(t, store)
	registerTestRepo(t, server, "s-plain", "plain/repo", "source", "", "")

	// Status reporting.
	store.status = kvsapi.StoreStatus{Enabled: true, Healthy: true, Mode: "raft", Role: "leader", LeaderID: "n1", Term: 2, PeerCount: 3, KeyCount: 4}
	statusResp := server.currentKVSStatus()
	if !statusResp.GetEnabled() || statusResp.GetLeaderId() != "n1" || statusResp.GetKeyCount() != 4 {
		t.Fatalf("kvs status = %+v", statusResp)
	}
	// Disabled status without a store.
	plainServer := &Server{}
	if status := plainServer.currentKVSStatus(); status.GetMode() != "disabled" {
		t.Fatalf("disabled status = %+v", status)
	}

	// Non-kvs repositories are not handled.
	if _, handled, err := server.resolveKVSPath(ctx, "s-plain", "file"); err != nil || handled {
		t.Fatalf("plain repo = handled=%v err=%v", handled, err)
	}
	// Missing repo and missing store.
	if _, handled, err := server.resolveKVSPath(ctx, "missing", "file"); err != nil || handled {
		t.Fatalf("missing repo = handled=%v err=%v", handled, err)
	}
	noStore := newDirectoryTestServer(t)
	registerTestRepo(t, noStore, "s-kvs", "kvs/product", "source", "", "kvs")
	if _, handled, err := noStore.resolveKVSPath(ctx, "s-kvs", "file"); !handled || status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing kvs store = handled=%v err=%v", handled, err)
	}

	// File, directory, empty directory and errors.
	resolved, handled, err := server.resolveKVSPath(ctx, "s-kvs", "file.txt")
	if err != nil || !handled || resolved == nil || resolved.isDir || resolved.size != 5 {
		t.Fatalf("file = %+v, %v, %v", resolved, handled, err)
	}
	resolved, handled, err = server.resolveKVSPath(ctx, "s-kvs", "dir")
	if err != nil || !handled || resolved == nil || !resolved.isDir || len(resolved.entries) != 1 {
		t.Fatalf("dir = %+v, %v, %v", resolved, handled, err)
	}
	if resolved, handled, err := server.resolveKVSPath(ctx, "s-kvs", "empty"); err != nil || !handled || resolved != nil {
		t.Fatalf("empty = %+v, %v, %v", resolved, handled, err)
	}
	store.statErr = errors.New("stat down")
	if _, _, err := server.resolveKVSPath(ctx, "s-kvs", "file.txt"); status.Code(err) != codes.Internal {
		t.Fatalf("stat error = %v", err)
	}
	store.statErr = nil
	store.listErr = errors.New("list down")
	if _, _, err := server.resolveKVSPath(ctx, "s-kvs", "dir"); status.Code(err) != codes.Internal {
		t.Fatalf("list error = %v", err)
	}
	store.listErr = nil

	// Response helpers.
	if resp := kvsLookupResponse("p", nil); resp.GetFound() {
		t.Fatalf("nil lookup = %+v", resp)
	}
	if resp := kvsLookupResponse("p", &kvsResolvedPath{isDir: true, size: 0}); !resp.GetFound() {
		t.Fatalf("dir lookup = %+v", resp)
	}
	if resp := kvsGetAttrResponse("p", &kvsResolvedPath{isDir: true}); resp.GetNlink() != 2 {
		t.Fatalf("dir attr = %+v", resp)
	}
	if resp := kvsGetAttrResponse("p", &kvsResolvedPath{size: -5}); resp.GetSize() != 0 {
		t.Fatalf("negative size attr = %+v", resp)
	}
	if resp := kvsGetAttrResponse("p", nil); resp.GetFound() {
		t.Fatalf("nil attr = %+v", resp)
	}
	if got := kvsChildLogicalPath("/", "child"); got != "/child" {
		t.Fatalf("root child = %q", got)
	}
	if got := kvsChildLogicalPath("/parent", "/child"); got != "/parent/child" {
		t.Fatalf("nested child = %q", got)
	}
}

func TestKVSIngestAndMutationsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := &fakeKVSStore{}
	server := newKVSTestServer(t, store)

	files := []*pb.FileMetadata{
		nil,
		{Path: "dir", BackendMetadata: map[string]string{"dir_hint": "true"}},
		{Path: "typed", BackendMetadata: map[string]string{"file_type": "1"}},
		{Path: "a.txt", Size: 5, InlineContent: []byte("hello")},
	}
	written, failed, err := server.ingestKVSFiles(ctx, "kvs/product", files)
	if err != nil || written != 1 || failed != 0 {
		t.Fatalf("ingest = %d, %d, %v", written, failed, err)
	}
	if len(store.writes) != 1 || store.writes[0].LogicalPath != "/kvs/product/a.txt" {
		t.Fatalf("writes = %+v", store.writes)
	}

	// Missing inline content and store errors.
	if _, failed, err := server.ingestKVSFiles(ctx, "kvs/product", []*pb.FileMetadata{{Path: "b.txt", Size: 3}}); err == nil || failed != 1 {
		t.Fatalf("missing content = %d, %v", failed, err)
	}
	store.upsertErr = errors.New("upsert down")
	if _, _, err := server.ingestKVSFiles(ctx, "kvs/product", []*pb.FileMetadata{{Path: "c.txt", InlineContent: []byte("x")}}); err == nil {
		t.Fatal("expected upsert error")
	}
	store.upsertErr = nil
	if written, failed, err := server.ingestKVSFiles(ctx, "kvs/product", []*pb.FileMetadata{{Path: "dir", BackendMetadata: map[string]string{"dir_hint": "true"}}}); err != nil || written != 0 || failed != 0 {
		t.Fatalf("all skipped = %d, %d, %v", written, failed, err)
	}
	// Missing store.
	if _, _, err := (&Server{}).ingestKVSFiles(ctx, "p", files); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing store ingest = %v", err)
	}

	// File delete: missing, directory, file success and error.
	if err := server.deleteKVSFile(ctx, "s-kvs", "missing.txt"); err != nil {
		t.Fatal(err)
	}
	if err := server.deleteKVSFile(ctx, "s-kvs", "dir"); err != nil {
		t.Fatal(err)
	}
	store.files = map[string][]byte{"/kvs/product/file.txt": []byte("x")}
	if err := server.deleteKVSFile(ctx, "s-kvs", "file.txt"); err != nil {
		t.Fatal(err)
	}
	if len(store.deletes) != 1 || store.deletes[0] != "/kvs/product/file.txt" {
		t.Fatalf("deletes = %v", store.deletes)
	}
	store.deleteErr = errors.New("delete down")
	if err := server.deleteKVSFile(ctx, "s-kvs", "file.txt"); err == nil {
		t.Fatal("expected delete error")
	}
	store.deleteErr = nil
	// Non-kvs repos are ignored.
	if err := server.deleteKVSFile(ctx, "s-plain", "file"); err != nil {
		t.Fatal(err)
	}

	// Recursive directory delete walks nested directories.
	store.dirs = map[string][]kvsapi.DirEntry{
		"/kvs/product/dir":        {{Name: "nested", IsDir: true}, {Name: "a.txt"}},
		"/kvs/product/dir/nested": {{Name: "b.txt"}},
	}
	store.deletes = nil
	filesDeleted, dirsDeleted, err := server.deleteKVSDirectory(ctx, "s-kvs", "dir")
	if err != nil || filesDeleted != 2 || dirsDeleted != 2 {
		t.Fatalf("dir delete = %d, %d, %v", filesDeleted, dirsDeleted, err)
	}
	if len(store.deletes) != 2 {
		t.Fatalf("dir deletes = %v", store.deletes)
	}
	// Walking errors bubble up.
	store.listErr = errors.New("walk down")
	if _, _, err := server.deleteKVSDirectory(ctx, "s-kvs", "dir"); err == nil {
		t.Fatal("expected walk error")
	}
	store.listErr = nil
	store.deleteErr = errors.New("delete down")
	if _, _, err := server.deleteKVSDirectory(ctx, "s-kvs", "dir"); err == nil {
		t.Fatal("expected directory delete error")
	}
	store.deleteErr = nil
	// Empty directory has no deletes.
	store.dirs["/kvs/product/empty"] = nil
	if filesDeleted, dirsDeleted, err := server.deleteKVSDirectory(ctx, "s-kvs", "empty"); err != nil || filesDeleted != 0 || dirsDeleted != 0 {
		t.Fatalf("empty dir = %d, %d, %v", filesDeleted, dirsDeleted, err)
	}
}

func TestKVSFileReadAndLookupTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	content := strings.Repeat("x", 130*1024)
	store := &fakeKVSStore{
		files: map[string][]byte{"/kvs/product/file.txt": []byte(content)},
		dirs:  map[string][]kvsapi.DirEntry{"/kvs/product/dir": {{Name: "file.txt"}}},
	}
	server := newKVSTestServer(t, store)

	// Lookup and GetAttr for files and directories.
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "kvs/product", Name: "file.txt"}); err != nil || !resp.GetFound() || resp.GetMode()&uint32(0o40000) != 0 {
		t.Fatalf("file lookup = %+v, %v", resp, err)
	}
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "kvs/product", Name: "dir"}); err != nil || !resp.GetFound() || resp.GetMode()&uint32(0o40000) == 0 {
		t.Fatalf("dir lookup = %+v, %v", resp, err)
	}
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "kvs/product", Name: "missing"}); err != nil || resp.GetFound() {
		t.Fatalf("missing lookup = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "kvs/product/file.txt"}); err != nil || !resp.GetFound() {
		t.Fatalf("file attr = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "kvs/product/dir"}); err != nil || !resp.GetFound() {
		t.Fatalf("dir attr = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "kvs/product/missing"}); err != nil || resp.GetFound() {
		t.Fatalf("missing attr = %+v, %v", resp, err)
	}

	// Full read chunks a large file.
	stream := &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "kvs/product/file.txt"}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 3 {
		t.Fatalf("chunks = %d", len(stream.chunks))
	}
	var total int
	for _, chunk := range stream.chunks {
		total += len(chunk.GetData())
	}
	if total != len(content) {
		t.Fatalf("read bytes = %d", total)
	}
	// Offset and size.
	stream = &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "kvs/product/file.txt", Offset: 10, Size: 5}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.chunks) != 1 || string(stream.chunks[0].GetData()) != "xxxxx" || stream.chunks[0].GetOffset() != 10 {
		t.Fatalf("offset read = %+v", stream.chunks)
	}
	// Offset past EOF and directory reads.
	stream = &fakeDataChunkServer{}
	if err := server.Read(&pb.ReadRequest{Path: "kvs/product/file.txt", Offset: int64(len(content))}, stream); err != nil || len(stream.chunks) != 0 {
		t.Fatalf("past EOF = %+v, %v", stream.chunks, err)
	}
	if err := server.Read(&pb.ReadRequest{Path: "kvs/product/dir"}, &fakeDataChunkServer{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("dir read = %v", err)
	}
	if err := server.Read(&pb.ReadRequest{Path: "kvs/product/missing"}, &fakeDataChunkServer{}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing read = %v", err)
	}
	store.readErr = errors.New("read down")
	if err := server.Read(&pb.ReadRequest{Path: "kvs/product/file.txt"}, &fakeDataChunkServer{}); status.Code(err) != codes.Internal {
		t.Fatalf("read error = %v", err)
	}
	store.readErr = nil
	// Send failure propagates.
	if err := server.Read(&pb.ReadRequest{Path: "kvs/product/file.txt"}, &fakeDataChunkServer{sendErr: errors.New("send down")}); err == nil {
		t.Fatal("expected send error")
	}
	// Unresolved paths are NotFound.
	if err := server.Read(&pb.ReadRequest{Path: "nope"}, &fakeDataChunkServer{}); status.Code(err) != codes.NotFound {
		t.Fatalf("unresolved read = %v", err)
	}

	// DeleteFile and DeleteDirectoryRecursive route through KVS.
	resp, err := server.DeleteFile(ctx, &pb.DeleteFileRequest{StorageId: "s-kvs", FilePath: "file.txt"})
	if err != nil || !resp.GetSuccess() {
		t.Fatalf("delete file = %+v, %v", resp, err)
	}
	dirResp, err := server.DeleteDirectoryRecursive(ctx, &pb.DeleteDirectoryRecursiveRequest{StorageId: "s-kvs", DirPath: "dir"})
	if err != nil || dirResp.GetFilesDeleted() != 1 {
		t.Fatalf("delete dir = %+v, %v", dirResp, err)
	}
	// KVS repository delete covers the full repository walk.
	repoResp, err := server.DeleteRepository(ctx, &pb.DeleteRepositoryOnNodeRequest{StorageId: "s-kvs"})
	if err != nil || !repoResp.GetSuccess() {
		t.Fatalf("delete repo = %+v, %v", repoResp, err)
	}
}

func TestFSAccessAndSimpleRPCsTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newFSTestServer(t)

	// Access enforcement denies reads before touching storage.
	ac := NewAccessControl(AccessControlOptions{PolicyFile: "/missing", Enforce: true})
	server.SetAccessControl(ac)
	if _, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "repo/docs/a.txt"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("lookup denied = %v", err)
	}
	if _, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "repo/docs/a.txt"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("getattr denied = %v", err)
	}
	if err := server.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, &fakeDataChunkServer{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("read denied = %v", err)
	}
	server.SetAccessControl(nil)

	// Managed namespace directories.
	for _, path := range []string{"doctor", "doctor/v1"} {
		if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: path}); err != nil || !resp.GetFound() {
			t.Fatalf("managed lookup %q = %+v, %v", path, resp, err)
		}
		if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: path}); err != nil || !resp.GetFound() {
			t.Fatalf("managed attr %q = %+v, %v", path, resp, err)
		}
	}

	// Intermediate directory cache short-circuit.
	server.intermediateDirCache.Store("cached/dir", true)
	if resp, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "cached/dir"}); err != nil || !resp.GetFound() {
		t.Fatalf("cached lookup = %+v, %v", resp, err)
	}
	if resp, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "cached/dir"}); err != nil || !resp.GetFound() {
		t.Fatalf("cached attr = %+v, %v", resp, err)
	}

	// Create/Write are explicit no-ops.
	if resp, err := server.Create(ctx, &pb.CreateRequest{ParentPath: "repo", Name: "new.txt"}); err == nil || resp.GetSuccess() {
		t.Fatalf("create = %+v, %v", resp, err)
	}
	if err := server.Write(nil); err == nil {
		t.Fatal("expected write error")
	}

	// Predictor access recording reads the client id from metadata.
	config := DefaultPredictorConfig()
	config.CleanupInterval = time.Hour
	server.predictor = NewPredictor(&fakeBlobFetcher{}, config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	clientCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("x-client-id", "client-1"))
	server.recordAccessForPredictor(clientCtx, "fs-storage", "docs/a.txt", "hash-a", "url", "main")
	server.recordAccessForPredictor(ctx, "fs-storage", "docs/a.txt", "hash-a", "url", "main")
}
