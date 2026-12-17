package kegcli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/kegauth"
	"github.com/radryc/monofs/internal/transport"
	"github.com/radryc/monofs/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

// validateRouterToken verifies that token is accepted by the router's gRPC
// auth layer by issuing a lightweight GetClusterInfo request.
func validateRouterToken(ctx context.Context, routerAddr, token string) error {
	if strings.TrimSpace(routerAddr) == "" {
		return fmt.Errorf("router address is empty")
	}
	var lastErr error
	backoff := 500 * time.Millisecond
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return lastErr
			case <-time.After(backoff):
			}
			backoff *= 2
		}
		lastErr = validateRouterTokenOnce(ctx, routerAddr, token)
		if lastErr == nil {
			return nil
		}
		if !isTransientRouterError(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

func validateRouterTokenOnce(ctx context.Context, routerAddr, token string) error {
	tr, err := transport.Load()
	if err != nil {
		return fmt.Errorf("load transport config: %w", err)
	}
	dialOpt, err := tr.DialOption()
	if err != nil {
		return fmt.Errorf("configure transport: %w", err)
	}
	conn, err := grpc.NewClient(routerAddr, dialOpt)
	if err != nil {
		return fmt.Errorf("connect to router %s: %w", routerAddr, err)
	}
	defer conn.Close()
	if strings.TrimSpace(token) != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	client := pb.NewMonoFSRouterClient(conn)
	_, err = client.GetClusterInfo(ctx, &pb.ClusterInfoRequest{})
	return err
}

func isTransientRouterError(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		// Non-gRPC errors (DNS/dial failures) are treated as transient.
		return true
	}
	switch st.Code() {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return true
	default:
		return false
	}
}

func splitScopes(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' })
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func runLogin(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(errOut)
	router := fs.String("router", "", "MonoFS router address")
	issuer := fs.String("issuer", "", "OIDC issuer URL")
	clientID := fs.String("client-id", "", "OIDC client ID (default: monofs)")
	clientSecret := fs.String("client-secret", "", "OIDC client secret (optional for public clients)")
	audience := fs.String("audience", "", "Expected OIDC audience (default: client ID)")
	scopesRaw := fs.String("scopes", "", "Space/comma separated OIDC scopes")
	rawToken := fs.String("token", "", "Use an existing bearer token instead of SSO login (also $MONOFS_TOKEN)")
	noBrowser := fs.Bool("no-browser", false, "Do not try to open a browser automatically")
	authCode := fs.Bool("auth-code", false, "Force Authorization Code + PKCE instead of device flow")
	redirectURI := fs.String("redirect-uri", "", "Loopback redirect URI for PKCE (must be registered with the IdP, e.g. http://127.0.0.1:18081/auth/callback)")
	status := fs.Bool("status", false, "Show login and mount status")
	timeout := fs.Duration("timeout", 5*time.Minute, "Maximum time to wait for SSO authorization")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if *status {
		return printAuthStatus(out)
	}
	if fs.NArg() > 0 {
		return usageError("usage: keg login [--issuer URL] [--client-id ID] [--router addr]")
	}

	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	credPath, err := CredentialsPath()
	if err != nil {
		return err
	}
	existing, _ := kegauth.LoadCredentials(credPath)

	pick := func(flagVal, envName, cfgVal, credVal, fallback string) string {
		if strings.TrimSpace(flagVal) != "" {
			return strings.TrimSpace(flagVal)
		}
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			return v
		}
		if strings.TrimSpace(cfgVal) != "" {
			return strings.TrimSpace(cfgVal)
		}
		if strings.TrimSpace(credVal) != "" {
			return strings.TrimSpace(credVal)
		}
		return fallback
	}

	effectiveRouter := pick(*router, "KEG_ROUTER", cfg.Router, credVal(existing, func(c *kegauth.Credentials) string { return c.Router }), "localhost:9090")
	effectiveIssuer := pick(*issuer, "KEG_OIDC_ISSUER", cfg.Issuer, credVal(existing, func(c *kegauth.Credentials) string { return c.Issuer }), "")
	if effectiveIssuer == "" {
		if v := strings.TrimSpace(os.Getenv("MONOFS_OIDC_ISSUER")); v != "" {
			effectiveIssuer = v
		}
	}
	effectiveClientID := pick(*clientID, "KEG_OIDC_CLIENT_ID", cfg.ClientID, credVal(existing, func(c *kegauth.Credentials) string { return c.ClientID }), "")
	if effectiveClientID == "" {
		effectiveClientID = strings.TrimSpace(os.Getenv("MONOFS_OIDC_CLIENT_ID"))
	}
	if effectiveClientID == "" {
		effectiveClientID = "monofs"
	}
	effectiveAudience := pick(*audience, "KEG_OIDC_AUDIENCE", cfg.Audience, credVal(existing, func(c *kegauth.Credentials) string { return c.Audience }), "")
	if effectiveAudience == "" {
		effectiveAudience = strings.TrimSpace(os.Getenv("MONOFS_OIDC_AUDIENCE"))
	}
	if effectiveAudience == "" {
		effectiveAudience = effectiveClientID
	}
	effectiveSecret := pick(*clientSecret, "KEG_OIDC_CLIENT_SECRET", cfg.ClientSecret, credVal(existing, func(c *kegauth.Credentials) string { return c.ClientSecret }), "")
	scopeStr := strings.TrimSpace(*scopesRaw)
	if scopeStr == "" {
		scopeStr = strings.TrimSpace(os.Getenv("KEG_OIDC_SCOPES"))
	}
	scopes := splitScopes(scopeStr)
	if len(scopes) == 0 {
		scopes = cfg.Scopes
	}
	if len(scopes) == 0 && existing != nil {
		scopes = existing.Scopes
	}

	staticToken := strings.TrimSpace(*rawToken)
	if staticToken == "" {
		staticToken = strings.TrimSpace(os.Getenv("MONOFS_TOKEN"))
	}

	var creds *kegauth.Credentials
	if staticToken != "" && (strings.TrimSpace(*rawToken) != "" || effectiveIssuer == "") {
		now := time.Now()
		creds = &kegauth.Credentials{
			Router:    effectiveRouter,
			Issuer:    effectiveIssuer,
			Audience:  effectiveAudience,
			Token:     &authz.TokenResponse{AccessToken: staticToken, TokenType: "Bearer", ObtainedAt: now.Unix()},
			UpdatedAt: now.UTC(),
		}
	} else {
		if effectiveIssuer == "" {
			return fmt.Errorf("SSO issuer is not configured: pass --issuer URL or set KEG_OIDC_ISSUER (or use --token)")
		}
		opts := kegauth.LoginOptions{
			Router:        effectiveRouter,
			Issuer:        effectiveIssuer,
			ClientID:      effectiveClientID,
			ClientSecret:  effectiveSecret,
			Audience:      effectiveAudience,
			Scopes:        scopes,
			Out:           out,
			PKCETimeout:   *timeout,
			ForceAuthCode: *authCode,
			RedirectURI:   strings.TrimSpace(*redirectURI),
		}
		if !*noBrowser {
			opts.BrowserOpen = openBrowser
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout+time.Minute)
		defer cancel()
		c, err := kegauth.Login(ctx, opts)
		if err != nil {
			return err
		}
		creds = c
	}

	// Validate the token against the router. Rejections (audience/issuer
	// mismatch) fail without touching stored credentials. Transient router
	// connectivity failures still persist the freshly approved credentials so
	// the user does not have to repeat the browser flow; the mount will pick
	// them up and recover once the router is reachable.
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer verifyCancel()
	verifyErr := validateRouterToken(verifyCtx, effectiveRouter, creds.Token.AccessToken)
	if verifyErr != nil && !isTransientRouterError(verifyErr) {
		return fmt.Errorf("router rejected credentials: %w (check --router, OIDC audience/client configuration)", verifyErr)
	}

	if err := kegauth.SaveCredentials(credPath, creds); err != nil {
		return err
	}
	cfg.Router = effectiveRouter
	if effectiveIssuer != "" {
		cfg.Issuer = effectiveIssuer
	}
	if effectiveClientID != "" {
		cfg.ClientID = effectiveClientID
	}
	if effectiveAudience != "" {
		cfg.Audience = effectiveAudience
	}
	if effectiveSecret != "" {
		cfg.ClientSecret = effectiveSecret
	}
	if len(scopes) > 0 {
		cfg.Scopes = scopes
	}
	if err := SaveConfig(cfg); err != nil {
		return err
	}
	if verifyErr != nil {
		fmt.Fprintf(errOut, "Warning: credentials saved, but router verification failed (%v). Start/check the router port-forward, then run 'keg init <path>'.\n", verifyErr)
	}

	fmt.Fprintf(out, "Logged in to %s\n", effectiveRouter)
	if creds.Issuer != "" {
		fmt.Fprintf(out, "  issuer: %s\n", creds.Issuer)
	}
	fmt.Fprintf(out, "  credentials: %s\n", credPath)
	if creds.Token.ExpiresIn > 0 {
		fmt.Fprintf(out, "  next: keg init <path>\n")
	} else {
		fmt.Fprintf(out, "  next: keg init <path>\n")
	}
	return nil
}

func credVal(c *kegauth.Credentials, fn func(*kegauth.Credentials) string) string {
	if c == nil {
		return ""
	}
	return fn(c)
}

func runLogout(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("logout", flag.ContinueOnError)
	fs.SetOutput(errOut)
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	credPath, err := CredentialsPath()
	if err != nil {
		return err
	}
	if err := os.Remove(credPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove credentials: %w", err)
	}
	reg, _ := LoadMounts()
	if reg != nil && len(reg.Mounts) > 0 {
		fmt.Fprintf(out, "Logged out. Note: %d keg mount(s) are still running; use 'keg unmount' to stop them.\n", len(reg.Mounts))
	} else {
		fmt.Fprintln(out, "Logged out.")
	}
	return nil
}
