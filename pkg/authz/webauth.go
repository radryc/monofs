package authz

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DiscoverEndpoints fetches OpenID provider metadata (authorization, token and
// device endpoints) for the given issuer.
func DiscoverEndpoints(ctx context.Context, issuer string, client *http.Client) (OAuthEndpoints, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	discoveryURL := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return OAuthEndpoints{}, fmt.Errorf("authz: build discovery request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return OAuthEndpoints{}, fmt.Errorf("authz: fetch discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return OAuthEndpoints{}, fmt.Errorf("authz: discovery returned %d", resp.StatusCode)
	}
	var doc struct {
		AuthorizationEndpoint       string   `json:"authorization_endpoint"`
		TokenEndpoint               string   `json:"token_endpoint"`
		DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint"`
		EndSessionEndpoint          string   `json:"end_session_endpoint"`
		ScopesSupported             []string `json:"scopes_supported"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return OAuthEndpoints{}, fmt.Errorf("authz: decode discovery: %w", err)
	}
	return OAuthEndpoints{
		AuthURL:         doc.AuthorizationEndpoint,
		TokenURL:        doc.TokenEndpoint,
		DeviceAuthURL:   doc.DeviceAuthorizationEndpoint,
		EndSessionURL:   doc.EndSessionEndpoint,
		ScopesSupported: doc.ScopesSupported,
	}, nil
}

// parseScopes splits a whitespace/comma separated scope list.
func parseScopes(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == ' ' || r == ',' })
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// filterSupportedScopes drops requested scopes the issuer does not advertise
// (keeping "openid" as a floor). When the issuer advertises nothing, the
// desired scopes are returned unchanged.
func filterSupportedScopes(desired, supported []string) []string {
	if len(supported) == 0 {
		return desired
	}
	set := make(map[string]struct{}, len(supported))
	for _, s := range supported {
		set[strings.ToLower(strings.TrimSpace(s))] = struct{}{}
	}
	out := make([]string, 0, len(desired))
	for _, s := range desired {
		if _, ok := set[strings.ToLower(strings.TrimSpace(s))]; ok {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		out = []string{"openid"}
	}
	return out
}

// routePrefixFromRedirect derives the web-auth mount prefix from the OIDC
// redirect URL. A redirect of ".../monofs/auth/callback" mounts login at
// "/monofs/auth/login" and callback at "/monofs/auth/callback".
func routePrefixFromRedirect(redirectURL string) string {
	u, err := url.Parse(strings.TrimSpace(redirectURL))
	if err != nil || strings.TrimSpace(u.Path) == "" {
		return "/auth"
	}
	p := strings.TrimSuffix(u.Path, "/")
	if strings.HasSuffix(p, "/callback") {
		p = strings.TrimSuffix(p, "/callback")
	} else if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[:i]
	}
	if p == "" {
		return "/auth"
	}
	return p
}

// sessionStore abstracts the session storage backend (in-memory or persistent).
type sessionStore interface {
	Create(Identity) (string, error)
	Get(string) (Identity, bool)
	Delete(string)
}

// WebAuthConfig configures the browser Authorization Code + PKCE login flow.
type WebAuthConfig struct {
	Issuer        string
	ClientID      string
	ClientSecret  string
	RedirectURL   string
	EndSessionURL string
	Scopes        []string
	// Endpoints may be provided explicitly (tests) or discovered from Issuer.
	Endpoints OAuthEndpoints
	// Verifier validates the returned id_token; its audience must be ClientID.
	Verifier TokenVerifier
	Sessions sessionStore
	// RoutePrefix defaults to "/auth" (=> /auth/login, /auth/callback, /auth/logout).
	RoutePrefix string
	// CookieName is the session cookie name (default "monofs_session").
	CookieName string
	Secure     bool
	// PostLoginRedirect is where the user lands after login (default "/").
	PostLoginRedirect string
	// RequireLogin, when true, challenges anonymous callers (browser -> redirect
	// to login, others -> 401). Callers with a valid session cookie or bearer
	// token pass through, so machine/service access is unaffected.
	RequireLogin bool
	// ExemptPaths are additional path prefixes always reachable without login
	// (health/metrics defaults are always exempt).
	ExemptPaths []string
	HTTPClient  *http.Client
	now         func() time.Time
}

// WebAuthenticator implements the browser OIDC login flow and a cookie/bearer
// aware middleware that attaches the resolved Identity to the request context.
type WebAuthenticator struct {
	cfg WebAuthConfig

	mu      sync.Mutex
	pending map[string]pendingLogin // state -> pkce verifier (same-process fast path)
	stateAE cipher.AEAD             // encrypts the PKCE verifier cookie shared across routers

	// endpointMu guards lazy discovery of the OAuth endpoints. Discovery is
	// deferred until a login/callback/logout needs an endpoint so a process
	// that starts before its identity provider can still mount the routes and
	// honour existing session cookies.
	endpointMu    sync.Mutex
	endpoints     OAuthEndpoints
	scopes        []string
	discoveryErr  error
	lastDiscovery time.Time
}

type pendingLogin struct {
	verifier string
	created  time.Time
}

// pendingCookie is the encrypted payload stored in the browser during the
// redirect to the IdP. Routers are replicated behind one Service, so the
// callback request may land on a different router than /auth/login. Keeping a
// short-lived encrypted PKCE verifier in an HttpOnly cookie makes the flow
// stateless and works across replicas (the encryption key is derived from the
// shared OIDC client secret).
type pendingCookie struct {
	State    string `json:"s"`
	Verifier string `json:"v"`
	Expires  int64  `json:"e"`
}

const (
	stateCookieName    = "monofs_oauth_state"
	verifierCookieName = "monofs_oauth_verifier"
	// DefaultSessionCookieName is the browser session cookie set by the OIDC
	// login flow. It is exported so middlewares can honour an existing session
	// even when the login routes are not mounted.
	DefaultSessionCookieName = "monofs_session"
	defaultSessionCK         = DefaultSessionCookieName
	pendingLoginMaxAge       = 10 * time.Minute
	sessionCookieMaxAge      = 12 * 3600 // 12 hours in seconds
)

// webAuthDiscoveryRetryInterval bounds how often a failed discovery is retried
// so a login page cannot hammer an identity provider that is still starting.
// A variable so tests can shorten it.
var webAuthDiscoveryRetryInterval = 5 * time.Second

// NewWebAuthenticator validates config and installs the browser login flow.
//
// OAuth endpoint discovery is deliberately deferred: a process that starts
// before its identity provider (a common ordering after a cluster restart)
// must still mount /auth/login and /auth/logout and keep honouring existing
// session cookies. Routes that need an endpoint resolve it lazily with retry
// via ensureEndpoints, so login starts working as soon as the IdP is reachable
// without restarting the process.
func NewWebAuthenticator(ctx context.Context, cfg WebAuthConfig) (*WebAuthenticator, error) {
	_ = ctx // retained for API compatibility; discovery is lazy
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, fmt.Errorf("authz: web auth requires client id")
	}
	if strings.TrimSpace(cfg.RedirectURL) == "" {
		return nil, fmt.Errorf("authz: web auth requires redirect URL")
	}
	if cfg.Verifier == nil {
		return nil, fmt.Errorf("authz: web auth requires a token verifier")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if envScopes := strings.TrimSpace(os.Getenv("MONOFS_OIDC_SCOPES")); envScopes != "" {
		cfg.Scopes = parseScopes(envScopes)
	} else if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"openid", "email", "groups", "profile"}
	}
	// Default session/state cookies to Secure when the redirect is HTTPS so
	// production deployments do not leak the session over cleartext.
	if !cfg.Secure {
		if u, err := url.Parse(strings.TrimSpace(cfg.RedirectURL)); err == nil && strings.EqualFold(u.Scheme, "https") {
			cfg.Secure = true
		}
	}
	if cfg.RoutePrefix == "" {
		cfg.RoutePrefix = routePrefixFromRedirect(cfg.RedirectURL)
	}
	if cfg.CookieName == "" {
		cfg.CookieName = defaultSessionCK
	}
	if cfg.PostLoginRedirect == "" {
		cfg.PostLoginRedirect = "/"
	}
	if cfg.Sessions == nil {
		sessionDir := strings.TrimSpace(os.Getenv("MONOFS_SESSION_DIR"))
		if sessionDir != "" {
			ps, err := NewPersistentSessionStore(filepath.Clean(sessionDir), 12*time.Hour)
			if err == nil {
				cfg.Sessions = ps
			} else {
				cfg.Sessions = NewSessionStore(12 * time.Hour)
			}
		} else {
			cfg.Sessions = NewSessionStore(12 * time.Hour)
		}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	stateKey := make([]byte, 32)
	if secret := strings.TrimSpace(cfg.ClientSecret); secret != "" {
		sum := sha256.Sum256([]byte("monofs-oauth-pending:" + secret))
		copy(stateKey, sum[:])
	} else if _, err := rand.Read(stateKey); err != nil {
		return nil, fmt.Errorf("authz: generate state key: %w", err)
	}
	block, err := aes.NewCipher(stateKey)
	if err != nil {
		return nil, fmt.Errorf("authz: state cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("authz: state gcm: %w", err)
	}
	return &WebAuthenticator{
		cfg:       cfg,
		pending:   make(map[string]pendingLogin),
		stateAE:   aead,
		endpoints: cfg.Endpoints,
		scopes:    filterSupportedScopes(cfg.Scopes, cfg.Endpoints.ScopesSupported),
	}, nil
}

func (w *WebAuthenticator) encodePendingCookie(state, verifier string) (string, error) {
	payload, err := json.Marshal(pendingCookie{
		State:    state,
		Verifier: verifier,
		Expires:  w.cfg.now().Add(pendingLoginMaxAge).Unix(),
	})
	if err != nil {
		return "", err
	}
	nonce := make([]byte, w.stateAE.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := w.stateAE.Seal(nonce, nonce, payload, []byte(stateCookieName))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (w *WebAuthenticator) decodePendingCookie(raw, state string) (pendingLogin, bool) {
	if strings.TrimSpace(raw) == "" || w.stateAE == nil {
		return pendingLogin{}, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(sealed) < w.stateAE.NonceSize() {
		return pendingLogin{}, false
	}
	nonce := sealed[:w.stateAE.NonceSize()]
	ciphertext := sealed[w.stateAE.NonceSize():]
	payload, err := w.stateAE.Open(nil, nonce, ciphertext, []byte(stateCookieName))
	if err != nil {
		return pendingLogin{}, false
	}
	var p pendingCookie
	if err := json.Unmarshal(payload, &p); err != nil {
		return pendingLogin{}, false
	}
	if p.State == "" || p.Verifier == "" || p.State != state {
		return pendingLogin{}, false
	}
	if w.cfg.now().Unix() > p.Expires {
		return pendingLogin{}, false
	}
	return pendingLogin{verifier: p.Verifier, created: time.Unix(p.Expires, 0).Add(-pendingLoginMaxAge)}, true
}

// ensureEndpoints resolves the OAuth endpoints, discovering them from the
// issuer when they were not configured explicitly. A failed discovery is
// cached briefly so repeated login attempts do not stampede a starting IdP;
// the next attempt after webAuthDiscoveryRetryInterval tries again.
func (w *WebAuthenticator) ensureEndpoints(ctx context.Context) (OAuthEndpoints, []string, error) {
	w.endpointMu.Lock()
	defer w.endpointMu.Unlock()

	eps := w.endpoints
	if eps.AuthURL != "" && eps.TokenURL != "" {
		return eps, w.scopes, nil
	}
	if w.discoveryErr != nil && time.Since(w.lastDiscovery) < webAuthDiscoveryRetryInterval {
		return OAuthEndpoints{}, nil, w.discoveryErr
	}
	issuer := strings.TrimSpace(w.cfg.Issuer)
	if issuer == "" {
		w.discoveryErr = fmt.Errorf("authz: OIDC endpoints are not configured and no issuer was provided")
		w.lastDiscovery = w.cfg.now()
		return OAuthEndpoints{}, nil, w.discoveryErr
	}

	// Holding the lock across discovery keeps concurrent login attempts from
	// issuing duplicate discovery calls. Login is rare and ctx bounds the wait.
	discovered, err := DiscoverEndpoints(ctx, issuer, w.cfg.HTTPClient)
	w.lastDiscovery = w.cfg.now()
	if err != nil {
		w.discoveryErr = err
		return OAuthEndpoints{}, nil, err
	}
	if eps.AuthURL == "" {
		eps.AuthURL = discovered.AuthURL
	}
	if eps.TokenURL == "" {
		eps.TokenURL = discovered.TokenURL
	}
	if eps.DeviceAuthURL == "" {
		eps.DeviceAuthURL = discovered.DeviceAuthURL
	}
	if eps.EndSessionURL == "" {
		eps.EndSessionURL = discovered.EndSessionURL
	}
	if len(w.cfg.Scopes) > 0 {
		w.scopes = filterSupportedScopes(w.cfg.Scopes, discovered.ScopesSupported)
	}
	if eps.AuthURL == "" || eps.TokenURL == "" {
		w.discoveryErr = fmt.Errorf("authz: discovery document is missing required endpoints")
		return OAuthEndpoints{}, nil, w.discoveryErr
	}
	w.discoveryErr = nil
	eps.ScopesSupported = discovered.ScopesSupported
	w.endpoints = eps
	return eps, w.scopes, nil
}

// WarmEndpoints resolves the discovery document ahead of the first login. It
// returns the discovery error so callers can retry (for example on a ticker)
// while an identity provider is still starting up.
func (w *WebAuthenticator) WarmEndpoints(ctx context.Context) error {
	_, _, err := w.ensureEndpoints(ctx)
	return err
}

func randToken() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("authz: generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// LoginHandler starts the login flow: generates PKCE + state, stores the
// verifier, and redirects the browser to the IdP.
func (w *WebAuthenticator) LoginHandler(rw http.ResponseWriter, r *http.Request) {
	eps, scopes, err := w.ensureEndpoints(r.Context())
	if err != nil {
		// The IdP may still be starting (a restart commonly brings this process
		// up first). Do not cache a broken login page: the next attempt retries.
		http.Error(rw, "login temporarily unavailable: identity provider discovery failed", http.StatusServiceUnavailable)
		return
	}
	pkce, err := GeneratePKCE()
	if err != nil {
		http.Error(rw, "login init failed", http.StatusInternalServerError)
		return
	}
	state, err := randToken()
	if err != nil {
		http.Error(rw, "login init failed", http.StatusInternalServerError)
		return
	}
	w.mu.Lock()
	// prune stale pending entries
	for s, p := range w.pending {
		if w.cfg.now().Sub(p.created) > pendingLoginMaxAge {
			delete(w.pending, s)
		}
	}
	w.pending[state] = pendingLogin{verifier: pkce.Verifier, created: w.cfg.now()}
	w.mu.Unlock()

	http.SetCookie(rw, &http.Cookie{
		Name:     stateCookieName,
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		Secure:   w.cfg.Secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(pendingLoginMaxAge / time.Second),
	})
	if sealed, err := w.encodePendingCookie(state, pkce.Verifier); err == nil {
		http.SetCookie(rw, &http.Cookie{
			Name:     verifierCookieName,
			Value:    sealed,
			Path:     "/",
			HttpOnly: true,
			Secure:   w.cfg.Secure,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int(pendingLoginMaxAge / time.Second),
		})
	}
	http.Redirect(rw, r, AuthCodeURL(eps.AuthURL, w.cfg.ClientID, w.cfg.RedirectURL, state, scopes, pkce), http.StatusFound)
}

// CallbackHandler completes the flow: validates state, exchanges the code,
// verifies the id_token, creates a session and sets the session cookie.
func (w *WebAuthenticator) CallbackHandler(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		http.Error(rw, "login denied: "+e, http.StatusUnauthorized)
		return
	}
	state := q.Get("state")
	code := q.Get("code")
	if state == "" || code == "" {
		http.Error(rw, "missing state or code", http.StatusBadRequest)
		return
	}
	if c, err := r.Cookie(stateCookieName); err != nil || c.Value != state {
		http.Error(rw, "state mismatch", http.StatusBadRequest)
		return
	}

	w.mu.Lock()
	pending, ok := w.pending[state]
	delete(w.pending, state)
	w.mu.Unlock()
	if !ok {
		// The callback can hit a different router replica than /auth/login.
		// Fall back to the encrypted verifier cookie carried by the browser.
		if c, err := r.Cookie(verifierCookieName); err == nil {
			pending, ok = w.decodePendingCookie(c.Value, state)
		}
	}
	if !ok {
		http.Error(rw, "unknown or expired login state", http.StatusBadRequest)
		return
	}

	eps, _, err := w.ensureEndpoints(r.Context())
	if err != nil {
		http.Error(rw, "login temporarily unavailable: identity provider discovery failed", http.StatusServiceUnavailable)
		return
	}
	tok, err := ExchangeCode(r.Context(), PKCEExchangeConfig{
		ClientID:     w.cfg.ClientID,
		ClientSecret: w.cfg.ClientSecret,
		RedirectURI:  w.cfg.RedirectURL,
		TokenURL:     eps.TokenURL,
		HTTPClient:   w.cfg.HTTPClient,
	}, code, pending.verifier)
	if err != nil {
		http.Error(rw, "code exchange failed", http.StatusUnauthorized)
		return
	}
	if tok.IDToken == "" {
		http.Error(rw, "no id_token returned", http.StatusUnauthorized)
		return
	}
	id, err := w.cfg.Verifier.Verify(r.Context(), tok.IDToken)
	if err != nil || id.IsAnonymous() {
		http.Error(rw, "id_token verification failed", http.StatusUnauthorized)
		return
	}

	// Store the id_token directly — any router can verify it without shared session state.
	http.SetCookie(rw, &http.Cookie{Name: stateCookieName, Path: "/", MaxAge: -1})
	http.SetCookie(rw, &http.Cookie{Name: verifierCookieName, Path: "/", MaxAge: -1})
	http.SetCookie(rw, &http.Cookie{
		Name:     w.cfg.CookieName,
		Value:    tok.IDToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   w.cfg.Secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   sessionCookieMaxAge,
	})
	http.Redirect(rw, r, w.cfg.PostLoginRedirect, http.StatusFound)
}

// LogoutHandler clears the local session and, when configured, performs
// RP-initiated logout against the IdP so the browser SSO session is also
// terminated. Without this, the next /auth/login is silently re-authenticated.
func (w *WebAuthenticator) LogoutHandler(rw http.ResponseWriter, r *http.Request) {
	cookieValue := ""
	if c, err := r.Cookie(w.cfg.CookieName); err == nil {
		cookieValue = c.Value
		w.cfg.Sessions.Delete(c.Value)
	}
	http.SetCookie(rw, &http.Cookie{Name: w.cfg.CookieName, Path: "/", MaxAge: -1})
	endpoint := strings.TrimSpace(w.cfg.EndSessionURL)
	if endpoint == "" {
		// A deployment may not configure the end-session URL explicitly; use
		// the one advertised by discovery when the IdP is reachable. Logout
		// still completes locally when discovery fails.
		if eps, _, epsErr := w.ensureEndpoints(r.Context()); epsErr == nil {
			endpoint = strings.TrimSpace(eps.EndSessionURL)
		}
	}
	if endpoint != "" {
		if target, err := url.Parse(endpoint); err == nil {
			q := target.Query()
			if cookieValue != "" {
				q.Set("id_token_hint", cookieValue)
			}
			if post := w.postLogoutRedirectURL(); post != "" {
				q.Set("post_logout_redirect_uri", post)
			}
			target.RawQuery = q.Encode()
			http.Redirect(rw, r, target.String(), http.StatusFound)
			return
		}
	}
	http.Redirect(rw, r, w.cfg.PostLoginRedirect, http.StatusFound)
}

// postLogoutRedirectURL returns an absolute post-logout URL derived from the
// login redirect origin and PostLoginRedirect.
func (w *WebAuthenticator) postLogoutRedirectURL() string {
	post := strings.TrimSpace(w.cfg.PostLoginRedirect)
	if post == "" {
		post = "/"
	}
	if strings.HasPrefix(post, "http://") || strings.HasPrefix(post, "https://") {
		return post
	}
	base, err := url.Parse(w.cfg.RedirectURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return ""
	}
	return base.Scheme + "://" + base.Host + "/" + strings.TrimPrefix(post, "/")
}

// identityFromRequest resolves the caller identity from the session cookie, then
// from a bearer token, else anonymous.
func (w *WebAuthenticator) identityFromRequest(r *http.Request) Identity {
	if c, err := r.Cookie(w.cfg.CookieName); err == nil && c.Value != "" {
		// JWT cookie: verifiable by any router instance without shared state.
		if id, err := w.cfg.Verifier.Verify(r.Context(), c.Value); err == nil {
			return id
		}
		// Fallback: opaque session ID (break-glass tokens / pre-existing sessions).
		if id, ok := w.cfg.Sessions.Get(c.Value); ok {
			return id
		}
	}
	if bearer := bearerFromHeader(r.Header.Get("Authorization")); bearer != "" {
		if id, err := w.cfg.Verifier.Verify(r.Context(), bearer); err == nil {
			return id
		}
	}
	return Identity{}
}

// Middleware attaches the resolved identity (cookie or bearer) to the request
// context. It never rejects (observe mode); gate specific routes with the
// identity in context.
func (w *WebAuthenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		ctx := ContextWithIdentity(r.Context(), w.identityFromRequest(r))
		next.ServeHTTP(rw, r.WithContext(ctx))
	})
}

// defaultExemptUIPaths are always reachable without a login.
// This keeps probes/scrapers working and allows public static bundles to load
// when the main HTML route is login-gated.
var defaultExemptUIPaths = []string{
	"/healthz",
	"/livez",
	"/readyz",
	"/-/health",
	"/metrics",
	"/favicon.ico",
	"/assets",
	"/static",
}

func (w *WebAuthenticator) isExempt(path string) bool {
	for _, p := range append(defaultExemptUIPaths, w.cfg.ExemptPaths...) {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

func wantsHTML(r *http.Request) bool {
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		return true
	}
	// Browser top-level navigations set Sec-Fetch-Mode: navigate.
	return r.Header.Get("Sec-Fetch-Mode") == "navigate"
}

// Handler mounts the auth routes and wraps everything else with the identity
// middleware. When RequireLogin is set, anonymous callers are challenged:
// browser navigations are redirected to /login, other requests get 401. Callers
// presenting a valid session cookie OR bearer token (machines/services) are
// always allowed — so machine-to-machine access is unaffected.
func (w *WebAuthenticator) Handler(next http.Handler) http.Handler {
	login := w.cfg.RoutePrefix + "/login"
	callback := w.cfg.RoutePrefix + "/callback"
	logout := w.cfg.RoutePrefix + "/logout"
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case login:
			w.LoginHandler(rw, r)
			return
		case callback:
			w.CallbackHandler(rw, r)
			return
		case logout:
			w.LogoutHandler(rw, r)
			return
		}

		id := w.identityFromRequest(r)
		if w.cfg.RequireLogin && id.IsAnonymous() && !w.isExempt(r.URL.Path) {
			if wantsHTML(r) {
				http.Redirect(rw, r, login, http.StatusFound)
			} else {
				http.Error(rw, "unauthorized", http.StatusUnauthorized)
			}
			return
		}
		next.ServeHTTP(rw, r.WithContext(ContextWithIdentity(r.Context(), id)))
	})
}
