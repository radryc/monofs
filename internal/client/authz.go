package client

import (
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// TokenSource yields a bearer token for an outgoing RPC. Implementations may
// refresh credentials before returning; the interceptor calls it per RPC so a
// long-lived client picks up rotated tokens.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// staticTokenSource adapts a fixed token string to TokenSource.
type staticTokenSource string

func (s staticTokenSource) Token(context.Context) (string, error) {
	return string(s), nil
}

// TokenSourceFunc adapts a function to TokenSource.
type TokenSourceFunc func(ctx context.Context) (string, error)

func (f TokenSourceFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

func resolveTokenSource(source TokenSource, static string) TokenSource {
	if source != nil {
		return source
	}
	if strings.TrimSpace(static) != "" {
		return staticTokenSource(static)
	}
	return nil
}

// bearerToken returns the current token from source, or "" when no source or
// token is configured. An error from the source fails the RPC with
// Unauthenticated so callers can prompt for re-login.
func bearerToken(ctx context.Context, source TokenSource) (string, error) {
	if source == nil {
		return "", nil
	}
	tok, err := source.Token(ctx)
	if err != nil {
		return "", status.Errorf(codes.Unauthenticated, "bearer credentials: %v", err)
	}
	return strings.TrimSpace(tok), nil
}

// bearerSourceUnaryClientInterceptor attaches a dynamically resolved bearer
// token to every unary call.
func bearerSourceUnaryClientInterceptor(source TokenSource) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		tok, err := bearerToken(ctx, source)
		if err != nil {
			return err
		}
		if tok != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// bearerSourceStreamClientInterceptor attaches a dynamically resolved bearer
// token to every stream.
func bearerSourceStreamClientInterceptor(source TokenSource) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		tok, err := bearerToken(ctx, source)
		if err != nil {
			return nil, err
		}
		if tok != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok)
		}
		return streamer(ctx, desc, cc, method, opts...)
	}
}

// bearerUnaryClientInterceptor attaches a fixed bearer token to every unary
// call.
func bearerUnaryClientInterceptor(token string) grpc.UnaryClientInterceptor {
	return bearerSourceUnaryClientInterceptor(staticTokenSource(token))
}

// bearerStreamClientInterceptor attaches a fixed bearer token to every stream.
func bearerStreamClientInterceptor(token string) grpc.StreamClientInterceptor {
	return bearerSourceStreamClientInterceptor(staticTokenSource(token))
}

// bearerDialOptions returns the dial options that attach the static token, or
// nil when no token is configured.
func bearerDialOptions(token string) []grpc.DialOption {
	if token == "" {
		return nil
	}
	return bearerSourceDialOptions(staticTokenSource(token))
}

// bearerSourceDialOptions returns dial options backed by a dynamic token
// source, or nil when source is nil.
func bearerSourceDialOptions(source TokenSource) []grpc.DialOption {
	if source == nil {
		return nil
	}
	return []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(bearerSourceUnaryClientInterceptor(source)),
		grpc.WithChainStreamInterceptor(bearerSourceStreamClientInterceptor(source)),
	}
}
