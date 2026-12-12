package main

import (
	"context"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestExecutorRequestAuthorized(t *testing.T) {
	tests := []struct {
		name   string
		token  string
		header string
		value  string
		want   bool
	}{
		{name: "bearer", token: "secret", header: "Authorization", value: "Bearer secret", want: true},
		{name: "dedicated header", token: "secret", header: "X-Monofs-Executor-Token", value: "secret", want: true},
		{name: "wrong token", token: "secret", header: "Authorization", value: "Bearer nope", want: false},
		{name: "missing token", token: "secret", want: false},
		{name: "no configured token", token: "", header: "Authorization", value: "Bearer secret", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/execute", nil)
			if tt.header != "" {
				req.Header.Set(tt.header, tt.value)
			}
			if got := executorRequestAuthorized(req, tt.token); got != tt.want {
				t.Fatalf("executorRequestAuthorized() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBearerUnaryClientInterceptor(t *testing.T) {
	var got string
	invoker := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
		md, _ := metadata.FromOutgoingContext(ctx)
		if values := md.Get("authorization"); len(values) > 0 {
			got = values[0]
		}
		return nil
	}
	interceptor := bearerUnaryClientInterceptor("secret")
	if err := interceptor(context.Background(), "/test", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if got != "Bearer secret" {
		t.Fatalf("authorization = %q, want %q", got, "Bearer secret")
	}
}

func TestBearerStreamClientInterceptor(t *testing.T) {
	var got string
	streamer := func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		md, _ := metadata.FromOutgoingContext(ctx)
		if values := md.Get("authorization"); len(values) > 0 {
			got = values[0]
		}
		return nil, nil
	}
	interceptor := bearerStreamClientInterceptor("secret")
	if _, err := interceptor(context.Background(), &grpc.StreamDesc{}, nil, "/test", streamer); err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if got != "Bearer secret" {
		t.Fatalf("authorization = %q, want %q", got, "Bearer secret")
	}
}
