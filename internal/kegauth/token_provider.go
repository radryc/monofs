package kegauth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

// TokenProvider loads credentials from disk and refreshes expired access
// tokens on demand. It is safe for concurrent use by gRPC interceptors.
type TokenProvider struct {
	Path       string
	HTTPClient *http.Client
	Now        func() time.Time

	mu      sync.Mutex
	creds   *Credentials
	loading bool
}

// NewTokenProvider creates a provider for the credentials file at path.
func NewTokenProvider(path string) *TokenProvider {
	return &TokenProvider{Path: path, Now: time.Now}
}

// Token returns a valid access token, refreshing it first when necessary.
func (p *TokenProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.creds == nil {
		creds, err := LoadCredentials(p.Path)
		if err != nil {
			return "", fmt.Errorf("load credentials: %w", err)
		}
		p.creds = creds
	}
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	creds := p.creds
	if creds.Token == nil || strings.TrimSpace(creds.Token.AccessToken) == "" {
		return "", fmt.Errorf("stored credentials contain no access token; run 'keg login'")
	}

	if creds.Token.MustRefreshSoon(now, 30*time.Second) || creds.Token.IsExpired(now) {
		if !creds.Token.CanRefresh() {
			if creds.Token.IsExpired(now) {
				return "", fmt.Errorf("access token expired and no refresh token is available; run 'keg login'")
			}
			return creds.Token.AccessToken, nil
		}
		if strings.TrimSpace(creds.TokenURL) == "" || strings.TrimSpace(creds.ClientID) == "" {
			if creds.Token.IsExpired(now) {
				return "", fmt.Errorf("access token expired and credentials lack refresh metadata; run 'keg login'")
			}
			return creds.Token.AccessToken, nil
		}
		refreshed, err := authz.RefreshToken(ctx, authz.RefreshTokenConfig{
			ClientID:     creds.ClientID,
			ClientSecret: creds.ClientSecret,
			TokenURL:     creds.TokenURL,
			HTTPClient:   p.HTTPClient,
		}, creds.Token.RefreshToken)
		if err != nil {
			if creds.Token.IsExpired(now) {
				return "", fmt.Errorf("refresh access token: %w (run 'keg login')", err)
			}
			return creds.Token.AccessToken, nil
		}
		// Some providers do not re-issue a refresh token on refresh; keep the old one.
		if refreshed.RefreshToken == "" {
			refreshed.RefreshToken = creds.Token.RefreshToken
		}
		if refreshed.IDToken == "" {
			refreshed.IDToken = creds.Token.IDToken
		}
		creds.Token = refreshed
		creds.UpdatedAt = now.UTC()
		if err := SaveCredentials(p.Path, creds); err != nil {
			// Keep using the refreshed token in memory; surface the save issue
			// only if the caller needs persistence.
			return refreshed.AccessToken, nil
		}
	}
	return creds.Token.AccessToken, nil
}

// Invalidate clears the cached credentials so the next Token call reloads
// from disk (used after external login/logout).
func (p *TokenProvider) Invalidate() {
	p.mu.Lock()
	p.creds = nil
	p.mu.Unlock()
}
