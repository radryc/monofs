package server

import (
	"context"
	"io"
	"log/slog"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/metastore"
)

func TestCanonicalDirectoryLookupTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newDirectoryTestServer(t)
	registerTestRepo(t, server, "canon", "canon/repo", "source", "", "")

	if err := server.db.Update(func(tx metastore.Tx) error {
		return server.upsertDirectoryMetadata(tx, "canon", "docs/sub", 0o755, 0, false)
	}); err != nil {
		t.Fatal(err)
	}

	lookup, err := server.Lookup(ctx, &pb.LookupRequest{ParentPath: "canon/repo/docs/sub"})
	if err != nil || !lookup.GetFound() || lookup.GetMode()&uint32(0o40000) == 0 {
		t.Fatalf("canonical lookup = %+v, %v", lookup, err)
	}
	attr, err := server.GetAttr(ctx, &pb.GetAttrRequest{Path: "canon/repo/docs/sub"})
	if err != nil || !attr.GetFound() || attr.GetMode()&uint32(0o40000) == 0 {
		t.Fatalf("canonical attr = %+v, %v", attr, err)
	}
	// Empty directory path is not canonical.
	if server.lookupCanonicalDirectory("canon", "") != nil {
		t.Fatal("empty dir path returned canonical metadata")
	}
}

func TestDeleteFileCorruptMetadataTierA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server := newFSTestServer(t)

	// Corrupt the stored metadata of an owned file so the delete path fails
	// while computing its size.
	if err := server.db.Update(func(tx metastore.Tx) error {
		return tx.Put(bucketMetadata, makeStorageKey("fs-storage", "root.txt"), []byte("bad-json"), 0)
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := server.DeleteFile(ctx, &pb.DeleteFileRequest{StorageId: "fs-storage", FilePath: "root.txt"})
	if err == nil || resp.GetSuccess() {
		t.Fatalf("corrupt delete = %+v, %v", resp, err)
	}
}

func TestPredictorHelpersTierA(t *testing.T) {
	t.Parallel()

	if got := getDirectory("plain.txt"); got != "" {
		t.Fatalf("getDirectory = %q", got)
	}
	if got := getDirectory("dir/file.txt"); got != "dir" {
		t.Fatalf("getDirectory nested = %q", got)
	}
	if got := getExtension("noext"); got != "" {
		t.Fatalf("getExtension = %q", got)
	}
	if got := getExtension("a/b.go"); got != ".go" {
		t.Fatalf("getExtension = %q", got)
	}

	config := DefaultPredictorConfig()
	config.IgnoreClientIDs = []string{"skip"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	predictor := NewPredictor(nil, config, logger)
	// Ignored clients return before touching state.
	before := predictor.GetStats()
	predictor.RecordAccess(context.Background(), "s", "f", "skip", &BlobMeta{BlobHash: "h"})
	after := predictor.GetStats()
	if before.MarkovChains != after.MarkovChains || before.Predictions != after.Predictions {
		t.Fatalf("ignored client changed stats: %+v -> %+v", before, after)
	}
}
