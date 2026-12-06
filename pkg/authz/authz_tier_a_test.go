package authz

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTierA_TokenResponseHelpers(t *testing.T) {
	now := time.Unix(1000, 0)
	tok := &TokenResponse{ExpiresIn: 60, ObtainedAt: 990}
	if tok.IsExpired(now) {
		t.Fatal("token expiring at 1050 should not be expired at 1000")
	}
	if !tok.IsExpired(time.Unix(1051, 0)) {
		t.Fatal("token should be expired after 1050")
	}
	if (&TokenResponse{}).IsExpired(now) {
		t.Fatal("token without ExpiresIn never expires")
	}
	if (&TokenResponse{ExpiresIn: 60}).IsExpired(now) {
		t.Fatal("token without ObtainedAt never expires")
	}
	if tok.CanRefresh() {
		t.Fatal("token without refresh_token cannot refresh")
	}
	if !(&TokenResponse{RefreshToken: "r"}).CanRefresh() {
		t.Fatal("token with refresh_token can refresh")
	}
	if tok.MustRefreshSoon(now, 30*time.Second) {
		t.Fatal("token with 50s left should not refresh within 30s")
	}
	if !tok.MustRefreshSoon(time.Unix(1040, 0), 30*time.Second) {
		t.Fatal("token with 10s left should refresh within 30s")
	}
	if (&TokenResponse{}).MustRefreshSoon(now, time.Second) {
		t.Fatal("no expiry means no proactive refresh")
	}
}

func TestTierA_DeviceAuthorize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("client_id") {
		case "badstatus":
			w.WriteHeader(http.StatusBadRequest)
		case "badjson":
			_, _ = w.Write([]byte("not json"))
		default:
			_ = json.NewEncoder(w).Encode(DeviceAuthResponse{DeviceCode: "dc", UserCode: "uc", ExpiresIn: 60})
		}
	}))
	defer srv.Close()

	client := NewDeviceFlowClient("ok", []string{"openid"}, OAuthEndpoints{DeviceAuthURL: srv.URL})
	resp, err := client.Authorize(context.Background())
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if resp.DeviceCode != "dc" || resp.Interval != 5 {
		t.Fatalf("Authorize = %+v (interval should default to 5)", resp)
	}

	bad := NewDeviceFlowClient("badstatus", nil, OAuthEndpoints{DeviceAuthURL: srv.URL})
	if _, err := bad.Authorize(context.Background()); err == nil {
		t.Fatal("non-200 authorize should fail")
	}
	badJSON := NewDeviceFlowClient("badjson", nil, OAuthEndpoints{DeviceAuthURL: srv.URL})
	if _, err := badJSON.Authorize(context.Background()); err == nil {
		t.Fatal("bad JSON authorize should fail")
	}
	badURL := NewDeviceFlowClient("ok", nil, OAuthEndpoints{DeviceAuthURL: "://bad"})
	if _, err := badURL.Authorize(context.Background()); err == nil {
		t.Fatal("bad device URL should fail")
	}
}

func newPollClient(t *testing.T, handler http.HandlerFunc, now func() time.Time) *DeviceFlowClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := NewDeviceFlowClient("cid", nil, OAuthEndpoints{TokenURL: srv.URL})
	c.sleep = func(time.Duration) {}
	if now != nil {
		c.now = now
	}
	return c
}

func TestTierA_DevicePoll(t *testing.T) {
	ctx := context.Background()
	dev := &DeviceAuthResponse{DeviceCode: "dc", Interval: 1, ExpiresIn: 60}

	// Pending then success.
	var calls int
	c := newPollClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
			return
		}
		_ = json.NewEncoder(w).Encode(TokenResponse{AccessToken: "at", RefreshToken: "rt"})
	}, nil)
	tok, err := c.Poll(ctx, dev)
	if err != nil || tok.AccessToken != "at" {
		t.Fatalf("Poll = %+v, %v", tok, err)
	}
	if tok.ObtainedAt == 0 {
		t.Fatal("ObtainedAt should be set")
	}

	// slow_down then access_denied.
	calls = 0
	c = newPollClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "slow_down"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "access_denied"})
	}, nil)
	if _, err := c.Poll(ctx, dev); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("access_denied error = %v", err)
	}

	// expired_token.
	c = newPollClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "expired_token"})
	}, nil)
	if _, err := c.Poll(ctx, dev); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired_token error = %v", err)
	}

	// Unknown error with a non-200 status.
	c = newPollClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "server_error"})
	}, nil)
	if _, err := c.Poll(ctx, dev); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("status error = %v", err)
	}

	// A device code that has already expired fails before polling.
	c = newPollClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("expired device code should not poll")
	}, func() time.Time { return time.Unix(1000, 0) })
	expired := &DeviceAuthResponse{DeviceCode: "dc", Interval: 1, ExpiresIn: -1}
	if _, err := c.Poll(ctx, expired); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("deadline error = %v", err)
	}

	// A transport error surfaces.
	c = newPollClient(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	c.Endpoints.TokenURL = "://bad"
	if _, err := c.Poll(ctx, dev); err == nil {
		t.Fatal("bad token URL should fail")
	}

	// A cancelled context surfaces after a pending response.
	c = newPollClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
	}, nil)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.Poll(cancelled, dev); err == nil {
		t.Fatal("cancelled context should fail")
	}
}

func TestTierA_TokenFiles(t *testing.T) {
	if err := SaveTokenFile("  ", &TokenResponse{}); err == nil {
		t.Fatal("empty path should fail")
	}
	root := t.TempDir()
	file := filepath.Join(root, "parent")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := SaveTokenFile(filepath.Join(file, "token.json"), &TokenResponse{}); err == nil {
		t.Fatal("unwritable parent should fail")
	}
	dir := filepath.Join(root, "tok.json")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := SaveTokenFile(dir, &TokenResponse{}); err == nil {
		t.Fatal("writing over a directory should fail")
	}

	path := filepath.Join(root, "sub", "token.json")
	if err := SaveTokenFile(path, &TokenResponse{AccessToken: "at"}); err != nil {
		t.Fatalf("SaveTokenFile: %v", err)
	}
	tok, err := LoadTokenFile(path)
	if err != nil || tok.AccessToken != "at" {
		t.Fatalf("LoadTokenFile = %+v, %v", tok, err)
	}
	if _, err := LoadTokenFile(filepath.Join(root, "missing.json")); err == nil {
		t.Fatal("missing token file should fail")
	}
	bad := filepath.Join(root, "bad.json")
	if err := os.WriteFile(bad, []byte("not json"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokenFile(bad); err == nil {
		t.Fatal("bad token JSON should fail")
	}
}

func TestTierA_RefreshToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") == "bad" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Form.Get("refresh_token") == "badjson" {
			_, _ = w.Write([]byte("not json"))
			return
		}
		_ = json.NewEncoder(w).Encode(TokenResponse{AccessToken: "new"})
	}))
	defer srv.Close()

	cfg := RefreshTokenConfig{ClientID: "c", ClientSecret: "s", TokenURL: srv.URL}
	tok, err := RefreshToken(context.Background(), cfg, "good")
	if err != nil || tok.AccessToken != "new" || tok.ObtainedAt == 0 {
		t.Fatalf("RefreshToken = %+v, %v", tok, err)
	}
	if _, err := RefreshToken(context.Background(), cfg, "bad"); err == nil {
		t.Fatal("non-200 refresh should fail")
	}
	if _, err := RefreshToken(context.Background(), cfg, "badjson"); err == nil {
		t.Fatal("bad refresh JSON should fail")
	}
	if _, err := RefreshToken(context.Background(), RefreshTokenConfig{TokenURL: "://bad"}, "x"); err == nil {
		t.Fatal("bad refresh URL should fail")
	}
}

func TestTierA_PersistentSessionStore(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPersistentSessionStore(file, time.Hour); err == nil {
		t.Fatal("a file as session dir should fail")
	}

	dir := filepath.Join(root, "sessions")
	ps, err := NewPersistentSessionStore(dir, time.Hour)
	if err != nil {
		t.Fatalf("NewPersistentSessionStore: %v", err)
	}
	sid, err := ps.Create(Identity{Subject: "alice"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if id, ok := ps.Get(sid); !ok || id.Subject != "alice" {
		t.Fatalf("Get = %+v, %v", id, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions.json")); err != nil {
		t.Fatalf("sessions.json missing: %v", err)
	}

	// A second store restores the session from disk.
	ps2, err := NewPersistentSessionStore(dir, time.Hour)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if id, ok := ps2.Get(sid); !ok || id.Subject != "alice" {
		t.Fatalf("restored Get = %+v, %v", id, ok)
	}

	ps2.Delete(sid)
	if _, ok := ps2.Get(sid); ok {
		t.Fatal("session should be deleted")
	}
	ps3, err := NewPersistentSessionStore(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ps3.Get(sid); ok {
		t.Fatal("deleted session should not be restored")
	}
	if ps3.SessionStore() == nil {
		t.Fatal("SessionStore() should not be nil")
	}

	// A corrupt snapshot is ignored.
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPersistentSessionStore(dir, time.Hour); err != nil {
		t.Fatalf("corrupt snapshot should not fail: %v", err)
	}
}

func TestTierA_SessionStoreSnapshotRestore(t *testing.T) {
	now := time.Unix(1000, 0)
	store := NewSessionStore(time.Hour)
	store.now = func() time.Time { return now }
	live, _ := store.Create(Identity{Subject: "live"})

	expired := "expired"
	store.sessions[expired] = Session{ID: expired, ExpiresAt: now.Add(-time.Minute)}

	snap := store.Snapshot()
	if _, ok := snap[live]; !ok {
		t.Fatal("live session missing from snapshot")
	}
	if _, ok := snap[expired]; ok {
		t.Fatal("expired session should not be snapshotted")
	}

	// Get evicts an expired session.
	if _, ok := store.Get(expired); ok {
		t.Fatal("expired session should not resolve")
	}
	if _, ok := store.sessions[expired]; ok {
		t.Fatal("expired session should be removed")
	}
	if _, ok := store.Get("missing"); ok {
		t.Fatal("unknown session should not resolve")
	}

	// Restore keeps only unexpired sessions.
	other := NewSessionStore(time.Hour)
	other.now = func() time.Time { return now }
	other.Restore(map[string]Session{
		"live":    {ID: "live", Identity: Identity{Subject: "live"}, ExpiresAt: now.Add(time.Hour)},
		"expired": {ID: "expired", ExpiresAt: now.Add(-time.Hour)},
	})
	if _, ok := other.Get("live"); !ok {
		t.Fatal("restore dropped a live session")
	}
	if _, ok := other.Get("expired"); ok {
		t.Fatal("restore kept an expired session")
	}
}

func TestTierA_ParsersAndRoutingHelpers(t *testing.T) {
	if got := parseScopes("openid, email  groups,,profile"); len(got) != 4 || got[0] != "openid" {
		t.Fatalf("parseScopes = %v", got)
	}
	if got := parseScopes("  "); len(got) != 0 {
		t.Fatalf("parseScopes(empty) = %v", got)
	}

	// No advertised scopes returns the desired list unchanged.
	if got := filterSupportedScopes([]string{"a", "b"}, nil); len(got) != 2 {
		t.Fatalf("filterSupportedScopes(no support) = %v", got)
	}
	// Only advertised scopes survive; the "openid" floor is kept.
	if got := filterSupportedScopes([]string{"openid", "groups"}, []string{"OpenID"}); len(got) != 1 || got[0] != "openid" {
		t.Fatalf("filterSupportedScopes = %v", got)
	}
	if got := filterSupportedScopes([]string{"groups"}, []string{"email"}); len(got) != 1 || got[0] != "openid" {
		t.Fatalf("filterSupportedScopes floor = %v", got)
	}

	cases := map[string]string{
		"https://app.example/monofs/auth/callback": "/monofs/auth",
		"https://app.example/auth/callback/":       "/auth",
		"https://app.example/auth/other":           "/auth",
		"https://app.example/":                     "/auth",
		"://bad":                                   "/auth",
		"":                                         "/auth",
	}
	for in, want := range cases {
		if got := routePrefixFromRedirect(in); got != want {
			t.Errorf("routePrefixFromRedirect(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTierA_DiscoverEndpointsErrors(t *testing.T) {
	if _, err := DiscoverEndpoints(context.Background(), "://bad", nil); err == nil {
		t.Fatal("bad issuer URL should fail")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad-status/.well-known/openid-configuration":
			w.WriteHeader(http.StatusInternalServerError)
		case "/bad-json/.well-known/openid-configuration":
			_, _ = w.Write([]byte("not json"))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_endpoint":        srvURL(r) + "/authorize",
				"token_endpoint":                srvURL(r) + "/token",
				"device_authorization_endpoint": srvURL(r) + "/device",
				"end_session_endpoint":          srvURL(r) + "/end",
				"scopes_supported":              []string{"openid", "email"},
			})
		}
	}))
	defer srv.Close()

	eps, err := DiscoverEndpoints(context.Background(), srv.URL, srv.Client())
	if err != nil || eps.AuthURL == "" || eps.EndSessionURL == "" || len(eps.ScopesSupported) != 2 {
		t.Fatalf("DiscoverEndpoints = %+v, %v", eps, err)
	}
	if _, err := DiscoverEndpoints(context.Background(), srv.URL+"/bad-status", srv.Client()); err == nil {
		t.Fatal("non-200 discovery should fail")
	}
	if _, err := DiscoverEndpoints(context.Background(), srv.URL+"/bad-json", srv.Client()); err == nil {
		t.Fatal("bad discovery JSON should fail")
	}
}

func srvURL(r *http.Request) string {
	return "http://" + r.Host
}

func tierAWebAuth(t *testing.T, cfg WebAuthConfig) *WebAuthenticator {
	t.Helper()
	if cfg.ClientID == "" {
		cfg.ClientID = "monofs"
	}
	if cfg.RedirectURL == "" {
		cfg.RedirectURL = "http://app/auth/callback"
	}
	if cfg.Verifier == nil {
		cfg.Verifier = tokenVerifierFunc(func(context.Context, string) (Identity, error) {
			return Identity{}, errors.New("nope")
		})
	}
	if cfg.Sessions == nil {
		cfg.Sessions = NewSessionStore(0)
	}
	wa, err := NewWebAuthenticator(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewWebAuthenticator: %v", err)
	}
	return wa
}

func TestTierA_WebAuthConstructorValidation(t *testing.T) {
	base := WebAuthConfig{
		ClientID:    "c",
		RedirectURL: "http://app/auth/callback",
		Verifier:    tokenVerifierFunc(func(context.Context, string) (Identity, error) { return Identity{}, nil }),
	}
	cases := []WebAuthConfig{
		{RedirectURL: base.RedirectURL, Verifier: base.Verifier},
		{ClientID: base.ClientID, Verifier: base.Verifier},
		{ClientID: base.ClientID, RedirectURL: base.RedirectURL},
	}
	for i, cfg := range cases {
		if _, err := NewWebAuthenticator(context.Background(), cfg); err == nil {
			t.Fatalf("case %d should fail validation", i)
		}
	}

	// HTTPS redirect defaults to Secure cookies and the env scope override wins.
	t.Setenv("MONOFS_OIDC_SCOPES", "openid email")
	wa, err := NewWebAuthenticator(context.Background(), WebAuthConfig{
		ClientID:    "c",
		RedirectURL: "https://app.example/auth/callback",
		Verifier:    base.Verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !wa.cfg.Secure {
		t.Fatal("https redirect should force Secure cookies")
	}
	if len(wa.cfg.Scopes) != 2 || wa.cfg.Scopes[1] != "email" {
		t.Fatalf("scopes = %v", wa.cfg.Scopes)
	}
}

func TestTierA_WebAuthEnsureEndpoints(t *testing.T) {
	ctx := context.Background()

	// No issuer and no endpoints: a cached, retryable error.
	wa := tierAWebAuth(t, WebAuthConfig{})
	if err := wa.WarmEndpoints(ctx); err == nil {
		t.Fatal("missing issuer should fail discovery")
	}
	// The failure is cached for the retry interval.
	if err := wa.WarmEndpoints(ctx); err == nil {
		t.Fatal("cached discovery error should be returned")
	}

	// Only one of AuthURL/TokenURL configured triggers discovery.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": "http://idp/authorize",
			"token_endpoint":         "http://idp/token",
		})
	}))
	defer srv.Close()
	wa2 := tierAWebAuth(t, WebAuthConfig{
		Issuer:    srv.URL,
		Endpoints: OAuthEndpoints{AuthURL: "http://explicit/authorize"},
	})
	eps, scopes, err := wa2.ensureEndpoints(ctx)
	if err != nil || eps.AuthURL != "http://explicit/authorize" || eps.TokenURL != "http://idp/token" || len(scopes) == 0 {
		t.Fatalf("ensureEndpoints = %+v, %v, %v", eps, scopes, err)
	}

	// Discovery missing required endpoints is an error.
	partial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"authorization_endpoint": "http://idp/authorize"})
	}))
	defer partial.Close()
	wa3 := tierAWebAuth(t, WebAuthConfig{Issuer: partial.URL})
	if err := wa3.WarmEndpoints(ctx); err == nil || !strings.Contains(err.Error(), "missing required") {
		t.Fatalf("partial discovery error = %v", err)
	}
}

func TestTierA_WebAuthLoginHandlerPrunesPending(t *testing.T) {
	wa := tierAWebAuth(t, WebAuthConfig{
		Endpoints: OAuthEndpoints{AuthURL: "http://idp/authorize", TokenURL: "http://idp/token"},
	})
	now := time.Unix(10_000, 0)
	wa.cfg.now = func() time.Time { return now }
	wa.pending["stale"] = pendingLogin{verifier: "v", created: now.Add(-pendingLoginMaxAge - time.Minute)}
	rec := httptest.NewRecorder()
	wa.LoginHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d", rec.Code)
	}
	if _, ok := wa.pending["stale"]; ok {
		t.Fatal("stale pending login was not pruned")
	}
}

func TestTierA_WebAuthCallbackErrors(t *testing.T) {
	ctx := context.Background()
	wa := tierAWebAuth(t, WebAuthConfig{
		Endpoints: OAuthEndpoints{AuthURL: "http://idp/authorize", TokenURL: "http://idp/token"},
	})

	cases := []struct {
		name   string
		target string
		cookie string
		code   int
	}{
		{"error param", "/auth/callback?error=denied", "", http.StatusUnauthorized},
		{"missing state", "/auth/callback?code=x", "", http.StatusBadRequest},
		{"missing code", "/auth/callback?state=x", "", http.StatusBadRequest},
		{"state cookie mismatch", "/auth/callback?code=x&state=x", "other", http.StatusBadRequest},
		{"unknown state", "/auth/callback?code=x&state=x", "x", http.StatusBadRequest},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		if tc.cookie != "" {
			req.AddCookie(&http.Cookie{Name: stateCookieName, Value: tc.cookie})
		}
		rec := httptest.NewRecorder()
		wa.CallbackHandler(rec, req)
		if rec.Code != tc.code {
			t.Fatalf("%s: status = %d, want %d", tc.name, rec.Code, tc.code)
		}
	}

	// A known state without reachable endpoints is a retryable 503.
	pendingWA := tierAWebAuth(t, WebAuthConfig{})
	pendingWA.pending["s"] = pendingLogin{verifier: "v", created: time.Now()}
	req := httptest.NewRequest(http.MethodGet, "/auth/callback?code=x&state=s", nil)
	req.AddCookie(&http.Cookie{Name: stateCookieName, Value: "s"})
	rec := httptest.NewRecorder()
	pendingWA.CallbackHandler(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("discovery failure status = %d", rec.Code)
	}

	// Exchange failures, missing id_token and verification failures.
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("code") {
		case "exchange-fails":
			w.WriteHeader(http.StatusBadRequest)
		case "no-id-token":
			_ = json.NewEncoder(w).Encode(TokenResponse{AccessToken: "at"})
		default:
			_ = json.NewEncoder(w).Encode(TokenResponse{AccessToken: "at", IDToken: "bad-token"})
		}
	}))
	defer tokenSrv.Close()

	flow := tierAWebAuth(t, WebAuthConfig{
		Endpoints: OAuthEndpoints{AuthURL: "http://idp/authorize", TokenURL: tokenSrv.URL},
	})
	for code, want := range map[string]int{
		"exchange-fails": http.StatusUnauthorized,
		"no-id-token":    http.StatusUnauthorized,
		"bad-token":      http.StatusUnauthorized,
	} {
		state := "s-" + code
		flow.pending[state] = pendingLogin{verifier: "v", created: time.Now()}
		req := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+code+"&state="+state, nil)
		req.AddCookie(&http.Cookie{Name: stateCookieName, Value: state})
		rec := httptest.NewRecorder()
		flow.CallbackHandler(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: status = %d, want %d", code, rec.Code, want)
		}
	}
	_ = ctx
}

func TestTierA_WebAuthLogoutVariants(t *testing.T) {
	// An end-session endpoint receives id_token_hint and post_logout_redirect_uri.
	wa := tierAWebAuth(t, WebAuthConfig{
		EndSessionURL:     "http://idp/end-session",
		PostLoginRedirect: "/home",
	})
	sid, _ := wa.cfg.Sessions.Create(Identity{Subject: "alice"})
	req := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: wa.cfg.CookieName, Value: sid})
	rec := httptest.NewRecorder()
	wa.LogoutHandler(rec, req)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if loc.Path != "/end-session" || loc.Query().Get("id_token_hint") != sid {
		t.Fatalf("logout redirect = %s", loc)
	}
	if loc.Query().Get("post_logout_redirect_uri") != "http://app/home" {
		t.Fatalf("post_logout_redirect_uri = %q", loc.Query().Get("post_logout_redirect_uri"))
	}
	if _, ok := wa.cfg.Sessions.Get(sid); ok {
		t.Fatal("session should be deleted on logout")
	}

	// An unparseable end-session endpoint falls back to the local redirect.
	bad := tierAWebAuth(t, WebAuthConfig{EndSessionURL: "://bad"})
	rec = httptest.NewRecorder()
	bad.LogoutHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/logout", nil))
	if rec.Header().Get("Location") != "/" {
		t.Fatalf("fallback logout location = %q", rec.Header().Get("Location"))
	}

	// An absolute post-login redirect is used as-is.
	abs := tierAWebAuth(t, WebAuthConfig{PostLoginRedirect: "https://elsewhere.example/done"})
	rec = httptest.NewRecorder()
	abs.LogoutHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/logout", nil))
	if rec.Header().Get("Location") != "https://elsewhere.example/done" {
		t.Fatalf("local redirect = %q", rec.Header().Get("Location"))
	}

	if got := abs.postLogoutRedirectURL(); got != "https://elsewhere.example/done" {
		t.Fatalf("postLogoutRedirectURL = %q", got)
	}
	invalid := tierAWebAuth(t, WebAuthConfig{RedirectURL: "not a url"})
	if got := invalid.postLogoutRedirectURL(); got != "" {
		t.Fatalf("invalid redirect origin = %q", got)
	}
}

func TestTierA_WebAuthIdentityFallbacksAndExempt(t *testing.T) {
	verifier := tokenVerifierFunc(func(_ context.Context, raw string) (Identity, error) {
		if raw == "id-token" {
			return Identity{Subject: "alice"}, nil
		}
		return Identity{}, errors.New("bad token")
	})
	wa := tierAWebAuth(t, WebAuthConfig{
		Verifier:    verifier,
		ExemptPaths: []string{"/public"},
	})

	// An opaque session id resolves through the session store.
	sid, _ := wa.cfg.Sessions.Create(Identity{Subject: "opaque"})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: wa.cfg.CookieName, Value: sid})
	if id := wa.identityFromRequest(req); id.Subject != "opaque" {
		t.Fatalf("opaque session identity = %+v", id)
	}
	// A cookie that is neither a JWT nor a session, with no bearer, is anonymous.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: wa.cfg.CookieName, Value: "garbage"})
	if id := wa.identityFromRequest(req); !id.IsAnonymous() {
		t.Fatalf("garbage cookie identity = %+v", id)
	}

	for _, p := range []string{"/public", "/public/x"} {
		if !wa.isExempt(p) {
			t.Fatalf("%s should be exempt", p)
		}
	}
	if wa.isExempt("/private") {
		t.Fatal("/private should not be exempt")
	}
	if !wantsHTML(func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		return r
	}()) {
		t.Fatal("Sec-Fetch-Mode navigate should count as HTML")
	}
}

func TestTierA_WebAuthHandlerRoutes(t *testing.T) {
	wa := tierAWebAuth(t, WebAuthConfig{
		Endpoints: OAuthEndpoints{AuthURL: "http://idp/authorize", TokenURL: "http://idp/token"},
	})
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := wa.Handler(next)

	// The callback route is mounted directly.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/callback", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("callback route status = %d", rec.Code)
	}
	// Logout route redirects.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/logout", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("logout route status = %d", rec.Code)
	}
	// Unrelated paths reach the wrapped handler.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("wrapped handler status = %d", rec.Code)
	}
}

func TestTierA_OIDCDiscoveryResolution(t *testing.T) {
	var jwksSrv *httptest.Server
	disc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": jwksSrv.URL + "/jwks"})
		case "/bad/.well-known/openid-configuration":
			w.WriteHeader(http.StatusInternalServerError)
		case "/badjson/.well-known/openid-configuration":
			_, _ = w.Write([]byte("not json"))
		case "/missing/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{})
		}
	}))
	defer disc.Close()
	jwksSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{}})
	}))
	defer jwksSrv.Close()

	v := &OIDCVerifier{cfg: OIDCConfig{
		Issuer:          disc.URL,
		HTTPClient:      disc.Client(),
		RefreshInterval: time.Hour,
		now:             time.Now,
	}}
	ctx := context.Background()
	url, err := v.resolveJWKSURL(ctx)
	if err != nil || url != jwksSrv.URL+"/jwks" {
		t.Fatalf("resolveJWKSURL = %q, %v", url, err)
	}
	// The resolved URL is cached.
	if _, err := v.resolveJWKSURL(ctx); err != nil {
		t.Fatal(err)
	}

	for _, issuer := range []string{disc.URL + "/bad", disc.URL + "/badjson", disc.URL + "/missing"} {
		bad := &OIDCVerifier{cfg: OIDCConfig{Issuer: issuer, HTTPClient: disc.Client(), now: time.Now}}
		if _, err := bad.resolveJWKSURL(ctx); err == nil {
			t.Fatalf("%s: expected discovery error", issuer)
		}
	}
	if _, err := (&OIDCVerifier{cfg: OIDCConfig{Issuer: "://bad", HTTPClient: disc.Client()}}).resolveJWKSURL(ctx); err == nil {
		t.Fatal("bad issuer URL should fail")
	}

	// fetchJWKS error paths.
	if _, err := v.fetchJWKS(ctx, "://bad"); err == nil {
		t.Fatal("bad JWKS URL should fail")
	}
	if _, err := v.fetchJWKS(ctx, jwksSrv.URL+"/jwks"); err == nil {
		t.Fatal("empty JWKS should fail")
	}
	badStatus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer badStatus.Close()
	if _, err := v.fetchJWKS(ctx, badStatus.URL); err == nil {
		t.Fatal("non-200 JWKS should fail")
	}
	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer badJSON.Close()
	if _, err := v.fetchJWKS(ctx, badJSON.URL); err == nil {
		t.Fatal("bad JWKS JSON should fail")
	}

	// Unknown kid after a successful refresh.
	idp := newTestIDP(t)
	iv := newTestVerifier(t, idp, time.Now())
	if _, err := iv.keyForKID(ctx, "unknown-kid"); err == nil {
		t.Fatal("unknown kid should fail after refresh")
	}
	// A stale cache is not used.
	iv.mu.Lock()
	iv.fetchedAt = time.Now().Add(-2 * iv.cfg.RefreshInterval)
	iv.mu.Unlock()
	if _, ok := iv.lookup(testKID); ok {
		t.Fatal("stale JWKS cache should miss")
	}
}

func TestTierA_OIDCClaimHelpers(t *testing.T) {
	if got := stringClaim(map[string]any{"x": 42}, "x"); got != "" {
		t.Fatalf("non-string claim = %q", got)
	}
	if got := clientIDClaim(map[string]any{"azp": "client"}, "client_id"); got != "client" {
		t.Fatalf("azp fallback = %q", got)
	}
	if got := stringSliceClaim(map[string]any{"g": []any{"a", 7, ""}}, "g"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("[]any claim = %v", got)
	}
	if got := stringSliceClaim(map[string]any{"g": []string{"a", "b"}}, "g"); len(got) != 2 {
		t.Fatalf("[]string claim = %v", got)
	}
	if got := stringSliceClaim(map[string]any{"g": "a b"}, "g"); len(got) != 2 {
		t.Fatalf("space-delimited claim = %v", got)
	}
	if got := stringSliceClaim(map[string]any{"g": ""}, "g"); got != nil {
		t.Fatalf("empty string claim = %v", got)
	}
	if got := stringSliceClaim(map[string]any{"g": 5}, "g"); got != nil {
		t.Fatalf("unsupported claim = %v", got)
	}
}

func TestTierA_OIDCTokenCacheEviction(t *testing.T) {
	v, err := NewOIDCVerifier(OIDCConfig{
		Issuer:         "https://idp",
		Audience:       "aud",
		JWKSURL:        "http://unused/jwks",
		TokenCacheSize: 1,
		TokenCacheTTL:  time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	v.tokenCacheStore("first", Identity{Subject: "a"}, nil)
	if _, ok := v.tokenCacheLookup("first"); !ok {
		t.Fatal("first token not cached")
	}
	// The cache is full and no entry is expired: the second store is dropped.
	v.tokenCacheStore("second", Identity{Subject: "b"}, nil)
	if _, ok := v.tokenCacheLookup("second"); ok {
		t.Fatal("second token should not be cached while full")
	}

	// Expired entries are swept so a new token can be stored.
	v.tokenMu.Lock()
	v.tokenCache["first"] = cachedIdentity{identity: Identity{Subject: "a"}, expiresAt: time.Now().Add(-time.Minute)}
	v.tokenMu.Unlock()
	v.tokenCacheStore("third", Identity{Subject: "c"}, nil)
	if _, ok := v.tokenCacheLookup("third"); !ok {
		t.Fatal("third token should be cached after eviction")
	}

	// A zero TTL disables caching.
	v.cfg.TokenCacheTTL = 0
	v.tokenCacheStore("never", Identity{}, nil)
	if _, ok := v.tokenCacheLookup("never"); ok {
		t.Fatal("zero TTL should not cache")
	}
	_ = future

	// Expired lookups evict the entry.
	v.tokenMu.Lock()
	v.tokenCache["old"] = cachedIdentity{expiresAt: time.Now().Add(-time.Second)}
	v.tokenMu.Unlock()
	if _, ok := v.tokenCacheLookup("old"); ok {
		t.Fatal("expired token should miss")
	}
}

func TestTierA_ResolverErrorPaths(t *testing.T) {
	boom := errors.New("boom")
	errSource := ownersErrSource{err: boom}
	r := NewOwnershipResolver(errSource, nil)
	ctx := context.Background()
	if _, _, err := r.IsOwner(ctx, "a/b", Identity{}); !errors.Is(err, boom) {
		t.Fatalf("IsOwner error = %v", err)
	}
	if _, err := r.Governed(ctx, "a/b"); !errors.Is(err, boom) {
		t.Fatalf("Governed error = %v", err)
	}
	if _, err := r.OwnersOf(ctx, []string{"a/b"}); !errors.Is(err, boom) {
		t.Fatalf("OwnersOf error = %v", err)
	}

	// CODEOWNERS provider errors are surfaced for ungoverned paths.
	provErr := CodeownersProviderFunc(func(context.Context) (*CodeownersFile, error) { return nil, boom })
	r2 := NewOwnershipResolver(mapOwnersSource{}, nil)
	r2.SetCodeownersProvider(provErr)
	if _, _, err := r2.IsOwner(ctx, "a/b", Identity{}); !errors.Is(err, boom) {
		t.Fatalf("IsOwner codeowners error = %v", err)
	}
	if _, err := r2.Governed(ctx, "a/b"); !errors.Is(err, boom) {
		t.Fatalf("Governed codeowners error = %v", err)
	}
	if _, err := r2.OwnersOf(ctx, []string{"a/b"}); !errors.Is(err, boom) {
		t.Fatalf("OwnersOf codeowners error = %v", err)
	}
}

type ownersErrSource struct{ err error }

func (o ownersErrSource) LoadOwners(context.Context, string) (*OwnersFile, error) {
	return nil, o.err
}

func TestTierA_OwnerRefAndCompiler(t *testing.T) {
	if got := (OwnerRef{Subject: "alice"}).String(); got != "alice" {
		t.Fatalf("OwnerRef.String = %q", got)
	}
	if _, err := parseOwnerRef("  "); err == nil {
		t.Fatal("empty owner ref should fail")
	}
	if _, err := parseOwnerRef("@  "); err == nil {
		t.Fatal("empty team handle should fail")
	}

	if _, err := ParseTeamMapping([]byte("version: 2\nteams: {}\n")); err == nil {
		t.Fatal("unsupported team mapping version should fail")
	}
	if got, ok := TeamMapping(nil).GroupFor("team"); got != "team" || ok {
		t.Fatalf("nil mapping GroupFor = %q, %v", got, ok)
	}

	grants, warnings := CompileGrants("p", nil, nil)
	if grants != nil || warnings != nil {
		t.Fatalf("CompileGrants(nil) = %v, %v", grants, warnings)
	}

	owners := &OwnersFile{Maintainers: []OwnerRef{{Team: "unmapped"}}}
	grants, warnings = CompileGrants("p", owners, TeamMapping{})
	if len(grants) != 1 || len(warnings) != 1 {
		t.Fatalf("CompileGrants = %v, %v", grants, warnings)
	}

	if _, err := ParseCodeowners([]byte("# only a comment\n")); err == nil {
		t.Fatal("CODEOWNERS with no rules should fail")
	}
	var nilCodeowners *CodeownersFile
	if nilCodeowners.OwnersFor("a") != nil {
		t.Fatal("nil CODEOWNERS OwnersFor should be nil")
	}
}

func TestTierA_InterceptorBranches(t *testing.T) {
	// Nil verifier and logger fall back to no-op/discard.
	a := NewAuthenticator(nil, nil, false)
	if a.Verifier == nil || a.Logger == nil {
		t.Fatal("defaults not applied")
	}

	var outcomes []string
	rejecting := NewAuthenticator(tokenVerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{}, errors.New("bad")
	}), nil, false)
	rejecting.Observe = func(o string) { outcomes = append(outcomes, o) }

	// An existing identity on the context is preserved when no bearer is set.
	ctx := ContextWithIdentity(context.Background(), Identity{Subject: "alice"})
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, _ := IdentityFromContext(r.Context()); id.Subject == "alice" {
			called = true
		}
	})
	rejecting.HTTPMiddleware(next).ServeHTTP(httptest.NewRecorder(), req)
	if !called {
		t.Fatal("existing identity should pass through")
	}

	// A session cookie is used as a bearer-token fallback.
	cookieAuth := NewAuthenticator(tokenVerifierFunc(func(_ context.Context, raw string) (Identity, error) {
		if raw == "id-token" {
			return Identity{Subject: "cookie-user"}, nil
		}
		return Identity{}, errors.New("bad")
	}), nil, false)
	cookieAuth.SessionCookie = "monofs_session"
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "monofs_session", Value: "id-token"})
	cookieSeen := false
	cookieNext := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, _ := IdentityFromContext(r.Context()); id.Subject == "cookie-user" {
			cookieSeen = true
		}
	})
	cookieAuth.HTTPMiddleware(cookieNext).ServeHTTP(httptest.NewRecorder(), req)
	if !cookieSeen {
		t.Fatal("session cookie should authenticate")
	}

	// Invalid tokens are rejected in enforce mode.
	enforce := NewAuthenticator(tokenVerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{}, errors.New("bad")
	}), nil, true)
	enforce.Observe = func(o string) { outcomes = append(outcomes, o) }
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer bad")
	rec := httptest.NewRecorder()
	enforce.HTTPMiddleware(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("enforce status = %d", rec.Code)
	}

	// Observe reports anonymous and rejected outcomes.
	rejecting.HTTPMiddleware(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	enforceReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	enforce.HTTPMiddleware(next).ServeHTTP(rec, enforceReq)
	if len(outcomes) < 2 {
		t.Fatalf("outcomes = %v", outcomes)
	}
}

func TestTierA_StaticTokenVerifierIgnoresEmpty(t *testing.T) {
	v := NewStaticTokenVerifier()
	v.Add("   ", Identity{Subject: "x"})
	if _, err := v.Verify(context.Background(), "   "); err == nil {
		t.Fatal("empty token should not be registered")
	}
}

func TestTierA_ClientCredentialsNoExpiry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(TokenResponse{AccessToken: "at"})
	}))
	defer srv.Close()
	var calls int
	c := &ClientCredentialsClient{
		ClientID:     "id",
		ClientSecret: "secret",
		TokenURL:     srv.URL,
		HTTPClient:   srv.Client(),
		now:          time.Now,
	}
	_ = calls
	tok, err := c.CachedToken(context.Background())
	if err != nil || tok.AccessToken != "at" {
		t.Fatalf("CachedToken = %+v, %v", tok, err)
	}
	// A token without ExpiresIn is treated as always expired, forcing a refresh.
	if !c.isExpired() {
		t.Fatal("token without expiry should be considered expired")
	}
	if _, err := c.CachedToken(context.Background()); err != nil {
		t.Fatalf("second CachedToken = %v", err)
	}
}

var _ = io.Discard
