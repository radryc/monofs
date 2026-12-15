package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/radryc/monofs/internal/transport"
	"google.golang.org/grpc"
	grpcmd "google.golang.org/grpc/metadata"
)

// adminAuthToken is populated from $MONOFS_TOKEN and overridden by --token.
// All Admin CLI requests that talk to the router or nodes attach it as a
// bearer token (HTTP Authorization header / gRPC authorization metadata).
var adminAuthToken = strings.TrimSpace(os.Getenv("MONOFS_TOKEN"))

func setAdminAuthToken(token string) {
	adminAuthToken = strings.TrimSpace(token)
}

// transportDialOption resolves the STRATA_TLS_* gRPC dial option. A malformed
// contract is fatal: the CLI cannot safely fall back to plaintext when the
// operator asked for TLS.
func transportDialOption(tr transport.Config) grpc.DialOption {
	opt, err := tr.DialOption()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: transport configuration: %v\n", err)
		os.Exit(1)
	}
	return opt
}

// transportHTTPClient returns base configured with the CLI transport settings
// and bearer-token injection for authenticated router HTTP endpoints.
func transportHTTPClient(tr transport.Config, base *http.Client) *http.Client {
	client, err := tr.HTTPClient(base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: transport configuration: %v\n", err)
		os.Exit(1)
	}
	if token := strings.TrimSpace(adminAuthToken); token != "" {
		client.Transport = &bearerRoundTripper{
			base:  client.Transport,
			token: token,
		}
	}
	return client
}

// bearerRoundTripper adds Authorization: Bearer <token> to outgoing HTTP
// requests unless the caller already supplied one.
type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (b *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	if strings.TrimSpace(b.token) == "" || strings.TrimSpace(req.Header.Get("Authorization")) != "" {
		return base.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	return base.RoundTrip(clone)
}

// withAdminAuth attaches the configured bearer token to a gRPC context.
func withAdminAuth(ctx context.Context) context.Context {
	token := strings.TrimSpace(adminAuthToken)
	if token == "" {
		return ctx
	}
	return grpcmd.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}
