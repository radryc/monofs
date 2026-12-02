package server

import (
	"context"
	"errors"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/fetcher"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeBlobFetcher struct {
	content    []byte
	prefetched bool
	err        error
	offset     int64
	length     int64
	calls      int
}

func (f *fakeBlobFetcher) CheckCacheSimple(context.Context, string, string) (bool, error) {
	return f.prefetched, nil
}

func (f *fakeBlobFetcher) FetchBlobSimple(_ context.Context, _, _, _, _, _ string, offset, length int64, _ fetcher.SourceType) ([]byte, error) {
	f.calls++
	f.offset, f.length = offset, length
	if f.err != nil {
		return nil, f.err
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= int64(len(f.content)) {
		return nil, nil
	}
	end := int64(len(f.content))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return append([]byte(nil), f.content[offset:end]...), nil
}

func (f *fakeBlobFetcher) Prefetch(context.Context, []*fetcher.FetchRequest, fetcher.SourceType) error {
	return nil
}

func (f *fakeBlobFetcher) StoreBlobBatch(context.Context, string, map[string][]byte) (int, int, error) {
	return 0, 0, nil
}

func newFSTestServer(t *testing.T) *Server {
	t.Helper()
	s := newDirectoryTestServer(t)
	ctx := context.Background()
	if _, err := s.RegisterRepository(ctx, &pb.RegisterRepositoryRequest{
		StorageId: "fs-storage", DisplayPath: "repo", Source: "https://example.com/repo.git",
	}); err != nil {
		t.Fatalf("RegisterRepository: %v", err)
	}
	if _, err := s.IngestFileBatch(ctx, &pb.IngestFileBatchRequest{
		StorageId: "fs-storage", DisplayPath: "repo", Source: "test",
		Files: []*pb.FileMetadata{
			{Path: "docs/a.txt", Mode: 0o644, Size: 5, Mtime: 1000, BlobHash: "hash-a"},
			{Path: "docs/empty.txt", Mode: 0o644, Size: 0, Mtime: 1000, BlobHash: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
			{Path: "root.txt", Mode: 0o644, Size: 3, Mtime: 1000, BlobHash: "hash-root"},
		},
	}); err != nil {
		t.Fatalf("IngestFileBatch: %v", err)
	}
	return s
}

func TestLookupAndGetAttrBranches(t *testing.T) {
	t.Parallel()
	s := newFSTestServer(t)
	ctx := context.Background()

	lookups := []struct {
		path  string
		found bool
		dir   bool
	}{
		{"", true, true},
		{"doctor", true, true},
		{"doctor/v1", true, true},
		{"repo", true, true},
		{"repo/docs", true, true},
		{"repo/docs/a.txt", true, false},
		{"missing", false, false},
	}
	for _, tt := range lookups {
		resp, err := s.Lookup(ctx, &pb.LookupRequest{ParentPath: tt.path})
		if err != nil {
			t.Fatalf("Lookup(%q): %v", tt.path, err)
		}
		if resp.Found != tt.found {
			t.Fatalf("Lookup(%q).Found = %v", tt.path, resp.Found)
		}
		if tt.found && tt.dir != (resp.Mode&uint32(0o40000) != 0) {
			t.Fatalf("Lookup(%q).Mode = %o", tt.path, resp.Mode)
		}

		attr, err := s.GetAttr(ctx, &pb.GetAttrRequest{Path: tt.path})
		if err != nil {
			t.Fatalf("GetAttr(%q): %v", tt.path, err)
		}
		if attr.Found != tt.found {
			t.Fatalf("GetAttr(%q).Found = %v", tt.path, attr.Found)
		}
	}

	// ParentPath + Name form.
	resp, err := s.Lookup(ctx, &pb.LookupRequest{ParentPath: "repo/docs", Name: "a.txt"})
	if err != nil || !resp.Found {
		t.Fatalf("parent/name lookup = %+v, %v", resp, err)
	}
}

func TestReadLocalBlob(t *testing.T) {
	t.Parallel()
	s := newFSTestServer(t)
	fake := &fakeBlobFetcher{content: []byte("hello world")}
	s.blobFetcher = fake

	stream := &mockReadStream{}
	if err := s.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, stream); err != nil {
		t.Fatalf("Read: %v", err)
	}
	var got string
	for _, chunk := range stream.chunks {
		got += string(chunk.Data)
	}
	if got != "hello world" || fake.calls != 1 {
		t.Fatalf("read = %q, calls = %d", got, fake.calls)
	}
	if stream.chunks[0].Offset != 0 {
		t.Fatalf("offset = %d", stream.chunks[0].Offset)
	}

	// Offset + size forwarded to the fetcher.
	fake = &fakeBlobFetcher{content: []byte("abcdef")}
	s.blobFetcher = fake
	stream = &mockReadStream{}
	if err := s.Read(&pb.ReadRequest{Path: "repo/root.txt", Offset: 2, Size: 3}, stream); err != nil {
		t.Fatalf("Read window: %v", err)
	}
	got = ""
	for _, chunk := range stream.chunks {
		got += string(chunk.Data)
	}
	if got != "cde" || fake.offset != 2 || fake.length != 3 {
		t.Fatalf("window = %q, offset/length = %d/%d", got, fake.offset, fake.length)
	}

	// Empty file short-circuits before the fetcher.
	fake = &fakeBlobFetcher{content: []byte("ignored")}
	s.blobFetcher = fake
	stream = &mockReadStream{}
	if err := s.Read(&pb.ReadRequest{Path: "repo/docs/empty.txt"}, stream); err != nil {
		t.Fatalf("Read empty: %v", err)
	}
	if len(stream.chunks) != 0 || fake.calls != 0 {
		t.Fatalf("empty read chunks/calls = %d/%d", len(stream.chunks), fake.calls)
	}
}

func TestReadErrorBranches(t *testing.T) {
	t.Parallel()
	s := newFSTestServer(t)

	stream := &mockReadStream{}
	if err := s.Read(&pb.ReadRequest{Path: "missing"}, stream); status.Code(err) != codes.NotFound {
		t.Fatalf("missing path = %v", err)
	}

	if err := s.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, &mockReadStream{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("nil fetcher = %v", err)
	}

	s.blobFetcher = &fakeBlobFetcher{err: errors.New("blob not found")}
	if err := s.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, &mockReadStream{}); status.Code(err) != codes.NotFound {
		t.Fatalf("blob not found = %v", err)
	}
	if !s.blobIsNegative("hash-a") {
		t.Fatal("missing blob was not negatively cached")
	}
	if err := s.Read(&pb.ReadRequest{Path: "repo/docs/a.txt"}, &mockReadStream{}); status.Code(err) != codes.NotFound {
		t.Fatalf("negative cached read = %v", err)
	}

	s.blobFetcher = &fakeBlobFetcher{err: errors.New("timeout")}
	if err := s.Read(&pb.ReadRequest{Path: "repo/root.txt"}, &mockReadStream{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("timeout = %v", err)
	}
}
