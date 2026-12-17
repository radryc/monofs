package kegauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

func TestCredentialsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "credentials.json")
	creds := &Credentials{
		Router:    "router:9090",
		Issuer:    "https://idp.example",
		TokenURL:  "https://idp.example/token",
		ClientID:  "keg",
		Scopes:    []string{"openid"},
		Token:     &authz.TokenResponse{AccessToken: "at", RefreshToken: "rt", ExpiresIn: 3600, ObtainedAt: time.Now().Unix()},
		UpdatedAt: time.Now().UTC(),
	}
	if err := SaveCredentials(path, creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	got, err := LoadCredentials(path)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if got.Router != creds.Router || got.Token.AccessToken != "at" || got.Token.RefreshToken != "rt" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	// Plain token file compatibility.
	plain := filepath.Join(t.TempDir(), "token.json")
	plainCreds := &Credentials{Token: &authz.TokenResponse{AccessToken: "plain"}}
	if err := authz.SaveTokenFile(plain, plainCreds.Token); err != nil {
		t.Fatalf("SaveTokenFile: %v", err)
	}
	got, err = LoadCredentials(plain)
	if err != nil || got.Token.AccessToken != "plain" {
		t.Fatalf("plain token load = %+v, %v", got, err)
	}
}

func TestTokenProviderReturnsValidToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	now := time.Unix(1_700_000_000, 0)
	creds := &Credentials{
		Router:   "router:9090",
		TokenURL: "http://unused/token",
		ClientID: "keg",
		Token:    &authz.TokenResponse{AccessToken: "valid", ExpiresIn: 3600, ObtainedAt: now.Unix()},
	}
	if err := SaveCredentials(path, creds); err != nil {
		t.Fatal(err)
	}
	p := NewTokenProvider(path)
	p.Now = func() time.Time { return now.Add(10 * time.Minute) }
	tok, err := p.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != "valid" {
		t.Fatalf("Token = %q, want valid", tok)
	}
}

func TestTokenProviderRefreshesAndPersists(t *testing.T) {
	var mu sync.Mutex
	var refreshTokenSeen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" {
			t.Errorf("grant_type = %q", r.Form.Get("grant_type"))
		}
		mu.Lock()
		refreshTokenSeen = r.Form.Get("refresh_token")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(authz.TokenResponse{
			AccessToken:  "new-at",
			RefreshToken: "rotated-rt",
			TokenType:    "Bearer",
			ExpiresIn:    3600,
		})
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "credentials.json")
	now := time.Unix(1_700_000_000, 0)
	creds := &Credentials{
		Router:   "router:9090",
		TokenURL: srv.URL,
		ClientID: "keg",
		Token:    &authz.TokenResponse{AccessToken: "old-at", RefreshToken: "rt-1", ExpiresIn: 60, ObtainedAt: now.Unix()},
	}
	if err := SaveCredentials(path, creds); err != nil {
		t.Fatal(err)
	}
	p := NewTokenProvider(path)
	p.Now = func() time.Time { return now.Add(55 * time.Second) } // inside 30s? 5s left -> refresh
	tok, err := p.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != "new-at" {
		t.Fatalf("Token = %q, want new-at", tok)
	}
	mu.Lock()
	seen := refreshTokenSeen
	mu.Unlock()
	if seen != "rt-1" {
		t.Fatalf("refresh token sent = %q, want rt-1", seen)
	}
	reloaded, err := LoadCredentials(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Token.AccessToken != "new-at" || reloaded.Token.RefreshToken != "rotated-rt" {
		t.Fatalf("persisted token = %+v", reloaded.Token)
	}
}

func TestTokenProviderExpiredWithoutRefreshFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	now := time.Unix(1_700_000_000, 0)
	creds := &Credentials{
		Token: &authz.TokenResponse{AccessToken: "old", ExpiresIn: 60, ObtainedAt: now.Unix()},
	}
	if err := SaveCredentials(path, creds); err != nil {
		t.Fatal(err)
	}
	p := NewTokenProvider(path)
	p.Now = func() time.Time { return now.Add(10 * time.Minute) }
	if _, err := p.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "keg login") {
		t.Fatalf("error = %v, want prompt to run keg login", err)
	}
}

func TestLoginDeviceFlow(t *testing.T) {
	var mux sync.Mutex
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/device":
			_ = json.NewEncoder(w).Encode(authz.DeviceAuthResponse{
				DeviceCode:      "dev-1",
				UserCode:        "WXYZ-1234",
				VerificationURI: "https://idp.example/activate",
				ExpiresIn:       600,
				Interval:        1,
			})
		case "/token":
			mux.Lock()
			polls++
			n := polls
			mux.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(authz.TokenResponse{AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 3600})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var opened string
	var out strings.Builder
	eps := authz.OAuthEndpoints{DeviceAuthURL: srv.URL + "/device", TokenURL: srv.URL + "/token"}
	creds, err := Login(context.Background(), LoginOptions{
		Router:      "router:9090",
		Issuer:      "https://idp.example",
		ClientID:    "keg",
		Scopes:      []string{"openid", "profile"},
		Endpoints:   &eps,
		Out:         &out,
		DeviceSleep: func(time.Duration) {},
		BrowserOpen: func(u string) error { opened = u; return nil },
	})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if creds.Token.AccessToken != "at-1" || creds.Token.RefreshToken != "rt-1" {
		t.Fatalf("unexpected token: %+v", creds.Token)
	}
	if creds.TokenURL != srv.URL+"/token" || creds.ClientID != "keg" || creds.Router != "router:9090" {
		t.Fatalf("unexpected credentials metadata: %+v", creds)
	}
	if opened == "" || !strings.Contains(out.String(), "WXYZ-1234") {
		t.Fatalf("opened=%q out=%q", opened, out.String())
	}
}

func TestLoginPKCEFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "code-123" || r.Form.Get("code_verifier") == "" {
			t.Errorf("unexpected token form: %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(authz.TokenResponse{AccessToken: "pkce-at", ExpiresIn: 600})
	}))
	defer srv.Close()

	eps := authz.OAuthEndpoints{AuthURL: "https://idp.example/authorize", TokenURL: srv.URL + "/token"}
	var out strings.Builder
	creds, err := Login(context.Background(), LoginOptions{
		Router:    "router:9090",
		Issuer:    "https://idp.example",
		ClientID:  "keg",
		Endpoints: &eps,
		Out:       &out,
		BrowserOpen: func(authURL string) error {
			u, err := url.Parse(authURL)
			if err != nil {
				return err
			}
			q := u.Query()
			state := q.Get("state")
			if state == "" || q.Get("code_challenge") == "" {
				t.Errorf("auth URL missing state/pkce: %s", authURL)
			}
			redirect := q.Get("redirect_uri")
			go func() {
				resp, err := http.Get(redirect + "?code=code-123&state=" + url.QueryEscape(state))
				if err == nil {
					resp.Body.Close()
				}
			}()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if creds.Token.AccessToken != "pkce-at" {
		t.Fatalf("access token = %q", creds.Token.AccessToken)
	}
}

func TestTokenProviderReloadsCredentialsAfterExternalLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	now := time.Unix(1_700_000_000, 0)
	old := &Credentials{
		Router:   "router:9090",
		TokenURL: "http://127.0.0.1:1/never",
		ClientID: "keg",
		Token:    &authz.TokenResponse{AccessToken: "old", RefreshToken: "rt-old", ExpiresIn: 60, ObtainedAt: now.Unix()},
	}
	if err := SaveCredentials(path, old); err != nil {
		t.Fatal(err)
	}
	p := NewTokenProvider(path)
	p.Now = func() time.Time { return now.Add(10 * time.Minute) }
	if _, err := p.Token(context.Background()); err == nil {
		t.Fatal("expected expired old token refresh to fail")
	}
	// Simulate an external `keg login` writing fresh credentials.
	fresh := &Credentials{
		Router: "router:9090",
		Token:  &authz.TokenResponse{AccessToken: "fresh", ExpiresIn: 3600, ObtainedAt: now.Unix()},
	}
	if err := SaveCredentials(path, fresh); err != nil {
		t.Fatal(err)
	}
	tok, err := p.Token(context.Background())
	if err != nil {
		t.Fatalf("Token after reload: %v", err)
	}
	if tok != "fresh" {
		t.Fatalf("Token = %q, want fresh", tok)
	}
}
