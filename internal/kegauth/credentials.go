// Package kegauth implements SSO login, credential storage, and token refresh
// for keg and for monofs-client mounts created by keg init.
package kegauth

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

// Credentials is the on-disk SSO credential record shared by keg and
// monofs-client. It includes the refresh metadata needed to renew tokens
// without another browser round trip.
type Credentials struct {
	Router       string               `json:"router,omitempty"`
	Issuer       string               `json:"issuer,omitempty"`
	TokenURL     string               `json:"token_endpoint,omitempty"`
	ClientID     string               `json:"client_id,omitempty"`
	ClientSecret string               `json:"client_secret,omitempty"`
	Audience     string               `json:"audience,omitempty"`
	Scopes       []string             `json:"scopes,omitempty"`
	Token        *authz.TokenResponse `json:"token,omitempty"`
	UpdatedAt    time.Time            `json:"updated_at,omitempty"`
}

// SaveCredentials atomically writes credentials with 0600 permissions.
func SaveCredentials(path string, creds *Credentials) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("credentials path is empty")
	}
	if creds == nil || creds.Token == nil {
		return fmt.Errorf("credentials token is required")
	}
	if creds.UpdatedAt.IsZero() {
		creds.UpdatedAt = time.Now().UTC()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create credentials dir: %w", err)
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write credentials: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install credentials: %w", err)
	}
	return nil
}

// LoadCredentials reads a credential record. For compatibility it also accepts
// a plain authz.TokenResponse JSON file produced by earlier tooling.
func LoadCredentials(path string) (*Credentials, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var creds Credentials
	if err := json.Unmarshal(data, &creds); err == nil && creds.Token != nil {
		return &creds, nil
	}
	var tok authz.TokenResponse
	if err := json.Unmarshal(data, &tok); err != nil {
		return nil, fmt.Errorf("decode credentials %s: %w", path, err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, fmt.Errorf("decode credentials %s: no token found", path)
	}
	return &Credentials{Token: &tok}, nil
}
