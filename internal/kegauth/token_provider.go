package kegauth

import (
	"context"
	"fmt"
	"net/http"
	"os"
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

	mu       sync.Mutex
	creds    *Credentials
	fileMod  time.Time
	fileSize int64
}

// NewTokenProvider creates a provider for the credentials file at path.
func NewTokenProvider(path string) *TokenProvider {
	return &TokenProvider{Path: path, Now: time.Now}
}

// loadFromDiskLocked reloads credentials when the file changed (or force is set).
func (p *TokenProvider) loadFromDiskLocked(force bool) error {
	info, err := os.Stat(p.Path)
	if err != nil {
		if p.creds == nil {
			return fmt.Errorf("load credentials: %w", err)
		}
		// Do not discard cached credentials when the file temporarily cannot
		// be stat'ed; refresh will surface the real error if the token expired.
		return nil
	}
	if !force && p.creds != nil && info.ModTime().Equal(p.fileMod) && info.Size() == p.fileSize {
		return nil
	}
	creds, err := LoadCredentials(p.Path)
	if err != nil {
		return fmt.Errorf("load credentials: %w", err)
	}
	p.creds = creds
	p.fileMod = info.ModTime()
	p.fileSize = info.Size()
	return nil
}

// Token returns a valid access token, refreshing it first when necessary. It
// reloads the credentials file when a new login replaces it so long-lived
// mounts recover without a restart.
func (p *TokenProvider) Token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := p.loadFromDiskLocked(attempt > 0); err != nil {
			return "", err
		}
		creds := p.creds
		if creds == nil || creds.Token == nil || strings.TrimSpace(creds.Token.AccessToken) == "" {
			return "", fmt.Errorf("stored credentials contain no access token; run 'keg login'")
		}

		if !creds.Token.MustRefreshSoon(now, 30*time.Second) && !creds.Token.IsExpired(now) {
			return creds.Token.AccessToken, nil
		}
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

		oldToken := creds.Token.AccessToken
		oldRefresh := creds.Token.RefreshToken
		refreshed, err := authz.RefreshToken(ctx, authz.RefreshTokenConfig{
			ClientID:     creds.ClientID,
			ClientSecret: creds.ClientSecret,
			TokenURL:     creds.TokenURL,
			HTTPClient:   p.HTTPClient,
		}, creds.Token.RefreshToken)
		if err != nil {
			// Another process may have refreshed and rotated the token file.
			// Reload from disk and retry once if it changed.
			if attempt == 0 {
				before := p.fileMod
				beforeSize := p.fileSize
				if reloadErr := p.loadFromDiskLocked(true); reloadErr == nil && p.creds != nil && p.creds.Token != nil {
					if p.creds.Token.AccessToken != oldToken || p.creds.Token.RefreshToken != oldRefresh ||
						!p.fileMod.Equal(before) || p.fileSize != beforeSize {
						continue
					}
				}
			}
			if creds.Token.IsExpired(now) {
				return "", fmt.Errorf("refresh access token: %w (run 'keg login')", err)
			}
			return creds.Token.AccessToken, nil
		}
		if refreshed.RefreshToken == "" {
			refreshed.RefreshToken = creds.Token.RefreshToken
		}
		if refreshed.IDToken == "" {
			refreshed.IDToken = creds.Token.IDToken
		}
		creds.Token = refreshed
		creds.UpdatedAt = now.UTC()
		if saveErr := SaveCredentials(p.Path, creds); saveErr != nil {
			return refreshed.AccessToken, nil
		}
		if info, statErr := os.Stat(p.Path); statErr == nil {
			p.fileMod = info.ModTime()
			p.fileSize = info.Size()
		}
		return creds.Token.AccessToken, nil
	}
	return "", fmt.Errorf("refresh access token failed; run 'keg login'")
}

// Invalidate clears the cached credentials so the next Token call reloads
// from disk (used after external login/logout).
func (p *TokenProvider) Invalidate() {
	p.mu.Lock()
	p.creds = nil
	p.fileMod = time.Time{}
	p.fileSize = 0
	p.mu.Unlock()
}
