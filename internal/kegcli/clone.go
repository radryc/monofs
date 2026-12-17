package kegcli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	monoclient "github.com/radryc/monofs/internal/client"
	"github.com/radryc/monofs/internal/ingestclient"
	"github.com/radryc/monofs/internal/kegauth"
	"github.com/radryc/monofs/internal/sessionapi"
)

func fetchWorkspaceRefs(ctx *MountContext) ([]ingestclient.WorkspaceRefView, error) {
	resp, err := ctx.Client().SendCommand("refs")
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("workspace refs: %s", resp.Error)
	}
	refs := make([]ingestclient.WorkspaceRefView, 0, len(resp.WorkspaceRefs))
	for _, r := range resp.WorkspaceRefs {
		refs = append(refs, ingestclient.WorkspaceRefView{
			DisplayPath: r.DisplayPath,
			Ref:         r.Ref,
			CommitHash:  r.CommitHash,
			Source:      r.Source,
		})
	}
	return refs, nil
}

func runClone(opts globalOptions, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("clone", flag.ContinueOnError)
	fs.SetOutput(errOut)
	refFlag := fs.String("ref", "", "Branch, tag, or commit to ingest (default main)")
	sourceID := fs.String("source-id", "", "Custom display path override")
	ingestionType := fs.String("ingestion-type", "git", "Ingestion backend type")
	fetchType := fs.String("fetch-type", "blob", "Fetch backend type")
	replicate := fs.Bool("replicate-data", false, "Replicate blob data to fetch backend during ingestion")
	wait := fs.Duration("wait", 30*time.Second, "How long to wait for the repository to appear in the workspace")
	if err := parseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return usageErrorf("usage: keg clone <url> [<dir>] [--ref branch]")
	}
	rawURL := strings.TrimSpace(fs.Arg(0))
	if rawURL == "" {
		return usageErrorf("usage: keg clone <url> [<dir>]")
	}
	if !strings.Contains(rawURL, "://") && !strings.HasPrefix(rawURL, "git@") {
		rawURL = "https://" + rawURL
	}

	ctx, err := resolveContext(opts)
	if err != nil {
		return err
	}
	if ctx.MountRoot == "" {
		return fmt.Errorf("clone requires an initialized keg mount (run 'keg init <path>')")
	}

	source, branch, err := ingestclient.ParseGitSource(rawURL, *refFlag)
	if err != nil {
		return err
	}
	expectedDisplay := strings.Trim(ingestclient.NormalizeRepoID(source), "/")

	refs, err := fetchWorkspaceRefs(ctx)
	if err != nil {
		return err
	}
	match := ingestclient.FindWorkspaceRef(refs, expectedDisplay, rawURL, source)
	if match == nil {
		cfg, _ := LoadConfig()
		credPath, _ := CredentialsPath()
		creds, _ := kegauth.LoadCredentials(credPath)
		staticToken := strings.TrimSpace(os.Getenv("MONOFS_TOKEN"))
		if creds == nil && staticToken == "" {
			return fmt.Errorf("repository is not present in the workspace and you are not logged in; run 'keg login' first")
		}
		router := ""
		var tokenSource func(context.Context) (string, error)
		if creds != nil {
			router = strings.TrimSpace(creds.Router)
			provider := kegauth.NewTokenProvider(credPath)
			tokenSource = provider.Token
		}
		if router == "" && cfg != nil {
			router = strings.TrimSpace(cfg.Router)
		}
		if router == "" && ctx.Mount != nil {
			router = strings.TrimSpace(ctx.Mount.Router)
		}
		if router == "" {
			router = strings.TrimSpace(os.Getenv("KEG_ROUTER"))
		}
		if router == "" {
			router = "localhost:9090"
		}
		clientID, _ := monoclient.LoadOrCreateClientID()

		fmt.Fprintf(out, "Repository %s is not in the workspace; ingesting %s\n", expectedDisplay, source)
		_, ingestErr := ingestclient.Ingest(context.Background(), ingestclient.Options{
			Router:      router,
			Source:      source,
			Ref:         branch,
			SourceID:    strings.TrimSpace(*sourceID),
			Ingestion:   *ingestionType,
			FetchType:   *fetchType,
			Replicate:   *replicate,
			ClientID:    clientID,
			Token:       staticToken,
			TokenSource: tokenSource,
			Out:         out,
		})
		if ingestErr != nil {
			return fmt.Errorf("clone: %w", ingestErr)
		}
		if resp, reloadErr := ctx.Client().SendCommand("reload"); reloadErr != nil || !resp.Success {
			if reloadErr != nil {
				return fmt.Errorf("reload workspace after ingest: %w", reloadErr)
			}
			return fmt.Errorf("reload workspace after ingest: %s", resp.Error)
		}
		deadline := time.Now().Add(*wait)
		for {
			refs, err = fetchWorkspaceRefs(ctx)
			if err == nil {
				if m := ingestclient.FindWorkspaceRef(refs, expectedDisplay, rawURL, source); m != nil {
					match = m
					break
				}
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if match == nil {
			return fmt.Errorf("ingestion completed but repository %s did not appear in the workspace within %s", expectedDisplay, *wait)
		}
	}

	displayPath := strings.Trim(match.DisplayPath, "/")
	if displayPath == "" {
		displayPath = expectedDisplay
	}
	repoPath := filepath.Join(ctx.MountRoot, filepath.FromSlash(displayPath))

	dirName := ""
	if fs.NArg() == 2 {
		dirName = fs.Arg(1)
	}
	if dirName == "" {
		dirName = filepath.Base(filepath.FromSlash(displayPath))
	}
	target := dirName
	if !filepath.IsAbs(target) {
		target = filepath.Join(ctx.Cwd, target)
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return err
	}
	mountRoot := CanonicalPath(ctx.MountRoot)
	cleanTarget := CanonicalPath(target)
	insideMount := cleanTarget == mountRoot || strings.HasPrefix(cleanTarget, mountRoot+string(filepath.Separator))
	if insideMount {
		// The virtual monorepo already exposes the repository at its display
		// path. The workspace root and repository roots are read-only for
		// symlink creation, so report the canonical workspace path instead of
		// trying to create a shortcut inside the mount.
		if cleanTarget != CanonicalPath(repoPath) {
			fmt.Fprintf(out, "Cloned %s\n", displayPath)
			fmt.Fprintf(out, "  already available at %s\n", repoPath)
			fmt.Fprintf(out, "  (cannot create a shortcut at %s: workspace root is read-only)\n", target)
		} else {
			fmt.Fprintf(out, "Cloned %s\n", displayPath)
			fmt.Fprintf(out, "  %s\n", repoPath)
		}
		fmt.Fprintf(out, "Next: cd %s && keg status\n", repoPath)
		return nil
	}
	if _, statErr := os.Lstat(target); statErr == nil {
		return fmt.Errorf("destination %q already exists", target)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create destination parent: %w", err)
	}
	if err := os.Symlink(repoPath, target); err != nil {
		return fmt.Errorf("create workspace shortcut %s: %w", target, err)
	}
	fmt.Fprintf(out, "Cloned %s\n", displayPath)
	fmt.Fprintf(out, "  %s -> %s\n", target, repoPath)
	fmt.Fprintf(out, "Next: cd %s && keg status\n", target)
	return nil
}

// keep sessionapi import for future clone status requests.
var _ = sessionapi.SessionRequest{}
