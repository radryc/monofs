package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radryc/monofs/internal/transport"
	"google.golang.org/grpc/metadata"
)

func TestBearerTransportInjectsAuthorization(t *testing.T) {
	previous := adminAuthToken
	defer setAdminAuthToken(previous)

	setAdminAuthToken("test-token")
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := transportHTTPClient(transport.Config{}, srv.Client())
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if got != "Bearer test-token" {
		t.Fatalf("Authorization = %q, want Bearer test-token", got)
	}
}

func TestWithAdminAuthAddsMetadata(t *testing.T) {
	previous := adminAuthToken
	defer setAdminAuthToken(previous)

	setAdminAuthToken("grpc-token")
	ctx := withAdminAuth(context.Background())
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		t.Fatal("withAdminAuth did not add outgoing metadata")
	}
	values := md.Get("authorization")
	if len(values) != 1 || values[0] != "Bearer grpc-token" {
		t.Fatalf("authorization metadata = %v, want [Bearer grpc-token]", values)
	}

	setAdminAuthToken("")
	ctx = withAdminAuth(context.Background())
	if _, ok := metadata.FromOutgoingContext(ctx); ok {
		t.Fatal("withAdminAuth added metadata without a token")
	}
}
