package kegauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

// LoginOptions configures an interactive SSO login.
type LoginOptions struct {
	Router       string
	Issuer       string
	ClientID     string
	ClientSecret string
	Audience     string
	Scopes       []string

	// Endpoints may be supplied directly (tests); otherwise discovered from Issuer.
	Endpoints  *authz.OAuthEndpoints
	HTTPClient *http.Client
	// ForceAuthCode skips the device flow even when the issuer advertises one.
	ForceAuthCode bool
	// RedirectURI overrides the loopback redirect for the PKCE flow. The host
	// and port must be listenable locally and registered with the IdP.
	RedirectURI string
	// BrowserOpen opens the verification/authorization URL. Defaults to
	// attempting the platform browser opener; errors are ignored.
	BrowserOpen func(url string) error
	// DeviceSleep is injectable for tests.
	DeviceSleep func(time.Duration)
	// Now is injectable for tests.
	Now func() time.Time
	// PKCETimeout bounds wait for the browser callback (default 5m).
	PKCETimeout time.Duration

	Out io.Writer
}

// Login runs the SSO login flow and returns credentials ready to save.
// It prefers the OAuth 2.0 Device Authorization Grant and falls back to
// Authorization Code + PKCE over a loopback redirect when the IdP does not
// advertise a device endpoint.
func Login(ctx context.Context, opts LoginOptions) (*Credentials, error) {
	if strings.TrimSpace(opts.Issuer) == "" && opts.Endpoints == nil {
		return nil, fmt.Errorf("OIDC issuer is required (use --issuer or set KEG_OIDC_ISSUER)")
	}
	if strings.TrimSpace(opts.ClientID) == "" {
		return nil, fmt.Errorf("OIDC client ID is required (use --client-id or set KEG_OIDC_CLIENT_ID)")
	}
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}

	endpoints, err := resolveEndpoints(ctx, opts, httpClient)
	if err != nil {
		return nil, err
	}
	if endpoints.TokenURL == "" {
		return nil, fmt.Errorf("identity provider metadata has no token_endpoint")
	}

	desiredScopes := opts.Scopes
	if len(desiredScopes) == 0 {
		desiredScopes = []string{"openid", "profile", "email", "offline_access"}
	}
	scopes := filterScopes(desiredScopes, endpoints.ScopesSupported)

	var tok *authz.TokenResponse
	if !opts.ForceAuthCode && strings.TrimSpace(endpoints.DeviceAuthURL) != "" {
		tok, err = loginDevice(ctx, opts, endpoints, scopes, httpClient)
	} else {
		if strings.TrimSpace(endpoints.AuthURL) == "" {
			return nil, fmt.Errorf("identity provider supports neither device flow nor authorization code flow")
		}
		tok, err = loginPKCE(ctx, opts, endpoints, scopes, httpClient)
	}
	if err != nil {
		return nil, err
	}
	if tok.ObtainedAt == 0 {
		tok.ObtainedAt = opts.Now().Unix()
	}

	return &Credentials{
		Router:       strings.TrimSpace(opts.Router),
		Issuer:       strings.TrimSpace(opts.Issuer),
		TokenURL:     endpoints.TokenURL,
		ClientID:     strings.TrimSpace(opts.ClientID),
		ClientSecret: opts.ClientSecret,
		Audience:     strings.TrimSpace(opts.Audience),
		Scopes:       scopes,
		Token:        tok,
		UpdatedAt:    opts.Now().UTC(),
	}, nil
}

func resolveEndpoints(ctx context.Context, opts LoginOptions, client *http.Client) (authz.OAuthEndpoints, error) {
	if opts.Endpoints != nil {
		return *opts.Endpoints, nil
	}
	eps, err := authz.DiscoverEndpoints(ctx, opts.Issuer, client)
	if err != nil {
		return authz.OAuthEndpoints{}, err
	}
	return eps, nil
}

func loginDevice(ctx context.Context, opts LoginOptions, eps authz.OAuthEndpoints, scopes []string, httpClient *http.Client) (*authz.TokenResponse, error) {
	flow := authz.NewDeviceFlowClient(opts.ClientID, scopes, eps)
	flow.ClientSecret = opts.ClientSecret
	flow.HTTPClient = httpClient
	if opts.DeviceSleep != nil {
		flow.SetSleep(opts.DeviceSleep)
	}
	dev, err := flow.Authorize(ctx)
	if err != nil {
		return nil, err
	}
	verifyURL := dev.VerificationURIComplete
	if verifyURL == "" {
		verifyURL = dev.VerificationURI
	}
	fmt.Fprintf(opts.Out, "Sign in to MonoFS using your SSO provider.\n")
	if verifyURL != "" {
		fmt.Fprintf(opts.Out, "  Open: %s\n", verifyURL)
	}
	if dev.UserCode != "" {
		fmt.Fprintf(opts.Out, "  Code: %s\n", dev.UserCode)
	}
	if opts.BrowserOpen != nil && verifyURL != "" {
		_ = opts.BrowserOpen(verifyURL)
	}
	fmt.Fprintf(opts.Out, "Waiting for authorization...\n")
	return flow.Poll(ctx, dev)
}

func loginPKCE(ctx context.Context, opts LoginOptions, eps authz.OAuthEndpoints, scopes []string, httpClient *http.Client) (*authz.TokenResponse, error) {
	pkce, err := authz.GeneratePKCE()
	if err != nil {
		return nil, err
	}
	stateBytes := make([]byte, 24)
	if _, err := rand.Read(stateBytes); err != nil {
		return nil, fmt.Errorf("generate state: %w", err)
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes)

	listenAddr := "127.0.0.1:0"
	callbackPath := "/callback"
	redirectURI := ""
	if strings.TrimSpace(opts.RedirectURI) != "" {
		u, parseErr := url.Parse(opts.RedirectURI)
		if parseErr != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid redirect URI %q", opts.RedirectURI)
		}
		listenAddr = u.Host
		if u.Path != "" {
			callbackPath = u.Path
		}
		redirectURI = opts.RedirectURI
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen for SSO callback on %s: %w", listenAddr, err)
	}
	defer ln.Close()
	if redirectURI == "" {
		redirectURI = "http://" + ln.Addr().String() + callbackPath
	}
	authURL := authz.AuthCodeURL(eps.AuthURL, opts.ClientID, redirectURI, state, scopes, pkce)

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if e := q.Get("error"); e != "" {
			http.Error(w, "SSO login failed: "+e, http.StatusBadRequest)
			select {
			case errCh <- fmt.Errorf("identity provider returned error: %s", e):
			default:
			}
			return
		}
		if q.Get("state") != state {
			http.Error(w, "SSO login state mismatch", http.StatusBadRequest)
			select {
			case errCh <- fmt.Errorf("SSO state mismatch"):
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "missing authorization code", http.StatusBadRequest)
			select {
			case errCh <- fmt.Errorf("missing authorization code"):
			default:
			}
			return
		}
		fmt.Fprintln(w, "MonoFS login complete. You can close this window.")
		select {
		case codeCh <- code:
		default:
		}
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(ln) }()
	defer server.Close()

	fmt.Fprintf(opts.Out, "Sign in to MonoFS using your SSO provider.\n  Open: %s\n", authURL)
	if opts.BrowserOpen != nil {
		_ = opts.BrowserOpen(authURL)
	}
	fmt.Fprintf(opts.Out, "Waiting for authorization...\n")

	timeout := opts.PKCETimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var code string
	select {
	case code = <-codeCh:
	case err := <-errCh:
		return nil, err
	case <-waitCtx.Done():
		return nil, fmt.Errorf("timed out waiting for SSO authorization: %w", waitCtx.Err())
	}

	return authz.ExchangeCode(ctx, authz.PKCEExchangeConfig{
		ClientID:     opts.ClientID,
		ClientSecret: opts.ClientSecret,
		RedirectURI:  redirectURI,
		TokenURL:     eps.TokenURL,
		HTTPClient:   httpClient,
	}, code, pkce.Verifier)
}

// filterScopes keeps only scopes advertised by the issuer (if any).
func filterScopes(desired, supported []string) []string {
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
