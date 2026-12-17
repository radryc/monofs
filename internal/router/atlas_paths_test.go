package router

import (
	"context"
	"testing"

	"github.com/radryc/monofs/internal/router/guardian"
	"google.golang.org/grpc/metadata"
)

func TestAtlasGuardianPathMapping(t *testing.T) {
	mapped, err := mapGuardianLogicalPath("/atlas/v1/pools/aws-eu.yaml")
	if err != nil {
		t.Fatalf("mapGuardianLogicalPath: %v", err)
	}
	if mapped.DisplayPath != "atlas" || mapped.RelativePath != "v1/pools/aws-eu.yaml" {
		t.Fatalf("mapped = %+v", mapped)
	}
	if guardianRepoStorageBackend(mapped.DisplayPath) != "kvs" {
		t.Fatalf("atlas should use shared KVS version storage")
	}
	if !guardian.IsSharedGuardianPath("/atlas/v1/pools/aws-eu.yaml") {
		t.Fatal("/atlas should be treated as a shared replicated prefix")
	}
	back, err := guardianLogicalPathFromPhysical(mapped.DisplayPath, mapped.RelativePath)
	if err != nil || back != "/atlas/v1/pools/aws-eu.yaml" {
		t.Fatalf("roundtrip = %q err=%v", back, err)
	}
}

func TestAttachKVSBearerAddsAuthorizationOnce(t *testing.T) {
	ctx := attachKVSBearer(context.Background(), "secret-token")
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		t.Fatal("missing outgoing metadata")
	}
	if vals := md.Get("authorization"); len(vals) != 1 || vals[0] != "Bearer secret-token" {
		t.Fatalf("authorization = %v", vals)
	}
	// Re-attaching must not duplicate the header for nested KVS calls.
	ctx = attachKVSBearer(ctx, "other-token")
	md, _ = metadata.FromOutgoingContext(ctx)
	if vals := md.Get("authorization"); len(vals) != 1 || vals[0] != "Bearer secret-token" {
		t.Fatalf("re-attached authorization = %v", vals)
	}
}
