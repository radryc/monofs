package workspacepr

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network down")
}

func withFailingHTTP(t *testing.T) {
	t.Helper()
	old := prHTTPClient
	prHTTPClient = &http.Client{Transport: failingTransport{}}
	t.Cleanup(func() { prHTTPClient = old })
}

func TestTierA_ParseHostVariants(t *testing.T) {
	cases := map[string]string{
		"git@github.com:org/repo.git": "github.com",
		"git@nohost":                  "",
		"https://github.com/org/repo": "github.com",
		"not a url":                   "",
		"://bad":                      "",
	}
	for input, want := range cases {
		if got := parseHost(input); got != want {
			t.Errorf("parseHost(%q) = %q, want %q", input, got, want)
		}
	}

	// SSH URL parseOwnerRepo without a colon yields an empty owner.
	owner, repo := parseOwnerRepo("git@nocolon")
	if owner != "" || repo != "" {
		t.Fatalf("parseOwnerRepo(git@nocolon) = %q/%q", owner, repo)
	}
	// URL with a single path segment yields an empty owner.
	owner, repo = parseOwnerRepo("https://github.com/single")
	if owner != "" || repo != "single" {
		t.Fatalf("parseOwnerRepo(single) = %q/%q", owner, repo)
	}
	owner, repo = parseOwnerRepo("://bad")
	if owner != "" || repo != "" {
		t.Fatalf("parseOwnerRepo(bad) = %q/%q", owner, repo)
	}
}

func TestTierA_DetectProviderUnparseable(t *testing.T) {
	if _, err := DetectProvider("git@nohost", "", "", ""); err == nil {
		t.Fatal("expected error for unparseable host")
	}
	if _, err := DetectProvider("", "", "", ""); err == nil {
		t.Fatal("expected error for empty URL")
	}
}

func TestTierA_GitHubCreateErrorPaths(t *testing.T) {
	ctx := context.Background()
	prov := &GitHubProvider{Token: "t"}
	if _, err := prov.Create(ctx, CreatePRRequest{RepoCloneURL: "https://github.com/noowner"}); err == nil {
		t.Fatal("expected owner/repo parse error")
	}
	// Malformed API base makes http.NewRequest fail.
	bad := &GitHubProvider{Token: "t", APIBase: "://bad"}
	if _, err := bad.Create(ctx, CreatePRRequest{RepoCloneURL: "https://github.com/org/repo.git"}); err == nil {
		t.Fatal("expected request construction error")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/error" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}))
	defer server.Close()

	errProv := &GitHubProvider{Token: "t", APIBase: server.URL + "/error"}
	if _, err := errProv.Create(ctx, CreatePRRequest{RepoCloneURL: "https://github.com/org/repo.git", Title: "x"}); err == nil {
		t.Fatal("expected API error status")
	}

	// Invalid JSON body is surfaced.
	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer badJSON.Close()
	jsonProv := &GitHubProvider{Token: "t", APIBase: badJSON.URL}
	if _, err := jsonProv.Create(ctx, CreatePRRequest{RepoCloneURL: "https://github.com/org/repo.git"}); err == nil {
		t.Fatal("expected decode error")
	}

	withFailingHTTP(t)
	netProv := &GitHubProvider{Token: "t", APIBase: "https://api.github.com"}
	if _, err := netProv.Create(ctx, CreatePRRequest{RepoCloneURL: "https://github.com/org/repo.git"}); err == nil {
		t.Fatal("expected transport error")
	}
	if err := netProv.ReportCheck(ctx, CheckRequest{
		RepoCloneURL: "https://github.com/org/repo.git", SHA: "abc", Name: "n",
	}); err == nil {
		t.Fatal("expected transport error for ReportCheck")
	}
	if err := netProv.RequestReviewers(ctx, ReviewersRequest{
		RepoCloneURL: "https://github.com/org/repo.git", PRNumber: "1", Reviewers: []string{"a"},
	}); err == nil {
		t.Fatal("expected transport error for RequestReviewers")
	}
}

func TestTierA_GitHubRequestReviewers(t *testing.T) {
	ctx := context.Background()
	prov := &GitHubProvider{Token: "t"}
	// All no-op guards.
	for _, req := range []ReviewersRequest{
		{RepoCloneURL: "https://github.com/org/repo.git", PRNumber: "1"},
		{RepoCloneURL: "https://github.com/org/repo.git", PRNumber: "", Reviewers: []string{"a"}},
		{RepoCloneURL: "https://github.com/org/repo.git", PRNumber: "1", Reviewers: []string{"  ", "@"}},
	} {
		if err := prov.RequestReviewers(ctx, req); err != nil {
			t.Fatalf("no-op RequestReviewers: %v", err)
		}
	}
	if err := prov.RequestReviewers(ctx, ReviewersRequest{
		RepoCloneURL: "https://github.com/noowner", PRNumber: "1", Reviewers: []string{"a"},
	}); err == nil {
		t.Fatal("expected owner/repo error")
	}
	_ = prov
}

func TestTierA_GitHubRequestReviewersSuccess(t *testing.T) {
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/repos/org/repo/pulls/7/requested_reviewers") {
			t.Errorf("path = %q", r.URL.Path)
		}
		data, _ := io.ReadAll(r.Body)
		gotBody = string(data)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	prov := &GitHubProvider{Token: "t", APIBase: server.URL}
	if err := prov.RequestReviewers(context.Background(), ReviewersRequest{
		RepoCloneURL: "https://github.com/org/repo.git",
		PRNumber:     "7",
		Reviewers:    []string{"@alice", " bob "},
	}); err != nil {
		t.Fatalf("RequestReviewers: %v", err)
	}
	if !strings.Contains(gotBody, `"alice"`) || !strings.Contains(gotBody, `"bob"`) {
		t.Fatalf("body = %s", gotBody)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer errServer.Close()
	errProv := &GitHubProvider{Token: "t", APIBase: errServer.URL}
	if err := errProv.RequestReviewers(context.Background(), ReviewersRequest{
		RepoCloneURL: "https://github.com/org/repo.git", PRNumber: "7", Reviewers: []string{"a"},
	}); err == nil {
		t.Fatal("expected API error")
	}
}

func TestTierA_GitHubReportCheckGuards(t *testing.T) {
	prov := &GitHubProvider{Token: "t"}
	ctx := context.Background()
	for _, req := range []CheckRequest{
		{RepoCloneURL: "https://github.com/org/repo.git", Name: "n"},
		{RepoCloneURL: "https://github.com/org/repo.git", SHA: "abc"},
	} {
		if err := prov.ReportCheck(ctx, req); err != nil {
			t.Fatalf("guard should be a no-op: %v", err)
		}
	}
	if err := prov.ReportCheck(ctx, CheckRequest{RepoCloneURL: "https://github.com/noowner", SHA: "abc", Name: "n"}); err == nil {
		t.Fatal("expected owner/repo error")
	}
	// A malformed API base makes request construction fail.
	bad := &GitHubProvider{Token: "t", APIBase: "://bad"}
	if err := bad.ReportCheck(ctx, CheckRequest{
		RepoCloneURL: "https://github.com/org/repo.git", SHA: "abc", Name: "n",
	}); err == nil {
		t.Fatal("expected request construction error")
	}
}

func TestTierA_TruncateDescription(t *testing.T) {
	if got := truncateDescription("  short  "); got != "short" {
		t.Fatalf("truncateDescription = %q", got)
	}
	long := strings.Repeat("x", 200)
	got := truncateDescription(long)
	if len([]rune(got)) != 140 {
		t.Fatalf("truncated length = %d, want 140", len([]rune(got)))
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated value = %q", got)
	}
}

func TestTierA_GitLabCreateErrorPaths(t *testing.T) {
	ctx := context.Background()
	prov := &GitLabProvider{Token: "t"}
	if _, err := prov.Create(ctx, CreatePRRequest{RepoCloneURL: "https://gitlab.com/noowner"}); err == nil {
		t.Fatal("expected owner/repo error")
	}
	bad := &GitLabProvider{Token: "t", BaseURL: "://bad"}
	if _, err := bad.Create(ctx, CreatePRRequest{RepoCloneURL: "https://gitlab.com/org/repo.git"}); err == nil {
		t.Fatal("expected request construction error")
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errServer.Close()
	if _, err := (&GitLabProvider{Token: "t", BaseURL: errServer.URL}).Create(ctx, CreatePRRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git",
	}); err == nil {
		t.Fatal("expected API error")
	}

	jsonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer jsonServer.Close()
	if _, err := (&GitLabProvider{Token: "t", BaseURL: jsonServer.URL}).Create(ctx, CreatePRRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git",
	}); err == nil {
		t.Fatal("expected decode error")
	}

	withFailingHTTP(t)
	if _, err := (&GitLabProvider{Token: "t"}).Create(ctx, CreatePRRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git",
	}); err == nil {
		t.Fatal("expected transport error")
	}
	if err := (&GitLabProvider{Token: "t"}).ReportCheck(ctx, CheckRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git", SHA: "abc", Name: "n",
	}); err == nil {
		t.Fatal("expected transport error for ReportCheck")
	}
}

func TestTierA_GitLabRequestReviewers(t *testing.T) {
	ctx := context.Background()
	prov := &GitLabProvider{Token: "t"}
	for _, req := range []ReviewersRequest{
		{RepoCloneURL: "https://gitlab.com/org/repo.git", PRNumber: "1"},
		{RepoCloneURL: "https://gitlab.com/org/repo.git", Reviewers: []string{"a"}},
		{RepoCloneURL: "https://gitlab.com/org/repo.git", PRNumber: "1", Reviewers: []string{" "}},
	} {
		if err := prov.RequestReviewers(ctx, req); err != nil {
			t.Fatalf("no-op RequestReviewers: %v", err)
		}
	}
	if err := prov.RequestReviewers(ctx, ReviewersRequest{
		RepoCloneURL: "https://gitlab.com/noowner", PRNumber: "1", Reviewers: []string{"a"},
	}); err == nil {
		t.Fatal("expected owner/repo error")
	}
	// An unreachable base URL makes every user lookup fail; the call then
	// becomes a no-op rather than an error.
	if err := (&GitLabProvider{Token: "t", BaseURL: "://bad"}).RequestReviewers(ctx, ReviewersRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git", PRNumber: "1", Reviewers: []string{"a"},
	}); err != nil {
		t.Fatalf("unresolvable reviewers should be skipped: %v", err)
	}

	// Users API returns 404 for every lookup: no IDs, so no update request.
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/users") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer missing.Close()
	if err := (&GitLabProvider{Token: "t", BaseURL: missing.URL}).RequestReviewers(ctx, ReviewersRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git", PRNumber: "1", Reviewers: []string{"ghost"},
	}); err != nil {
		t.Fatalf("unresolvable reviewers should be skipped: %v", err)
	}

	// Successful resolve + update (PUT).
	var sawPut bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/users") {
			_, _ = w.Write([]byte(`[{"id":42}]`))
			return
		}
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/merge_requests/9") {
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			if got := r.PostForm.Get("reviewer_ids[]"); got != "42" {
				t.Errorf("reviewer_ids[] = %q", got)
			}
			sawPut = true
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	if err := (&GitLabProvider{Token: "t", BaseURL: server.URL}).RequestReviewers(ctx, ReviewersRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git", PRNumber: "9", Reviewers: []string{"@alice"},
	}); err != nil {
		t.Fatalf("RequestReviewers: %v", err)
	}
	if !sawPut {
		t.Fatal("expected an update request")
	}

	// Update API error is surfaced.
	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/users") {
			_, _ = w.Write([]byte(`[{"id":42}]`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer errServer.Close()
	if err := (&GitLabProvider{Token: "t", BaseURL: errServer.URL}).RequestReviewers(ctx, ReviewersRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git", PRNumber: "9", Reviewers: []string{"alice"},
	}); err == nil {
		t.Fatal("expected update API error")
	}
}

func TestTierA_GitLabResolveUserID(t *testing.T) {
	ctx := context.Background()
	prov := &GitLabProvider{Token: "t"}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("username") {
		case "empty":
			_, _ = w.Write([]byte(`[]`))
		case "badjson":
			_, _ = w.Write([]byte(`not json`))
		default:
			_, _ = w.Write([]byte(`[{"id":5}]`))
		}
	}))
	defer server.Close()

	if id, err := prov.resolveUserID(ctx, server.URL, "alice"); err != nil || id != 5 {
		t.Fatalf("resolveUserID = %d, %v", id, err)
	}
	if _, err := prov.resolveUserID(ctx, server.URL, "empty"); err == nil {
		t.Fatal("expected not-found error")
	}
	if _, err := prov.resolveUserID(ctx, server.URL, "badjson"); err == nil {
		t.Fatal("expected decode error")
	}
	if _, err := prov.resolveUserID(ctx, "://bad", "alice"); err == nil {
		t.Fatal("expected request construction error")
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer errServer.Close()
	if _, err := prov.resolveUserID(ctx, errServer.URL, "alice"); err == nil {
		t.Fatal("expected API error")
	}
}

func TestTierA_GitLabReportCheckStates(t *testing.T) {
	states := []struct {
		in   CheckState
		want string
	}{
		{CheckStatePending, "pending"},
		{CheckStateSuccess, "success"},
		{CheckStateFailure, "failed"},
		{CheckStateError, "failed"},
		{CheckState("other"), "failed"},
	}
	for _, tc := range states {
		tc := tc
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			if got := r.PostForm.Get("state"); got != tc.want {
				t.Errorf("state = %q, want %q", got, tc.want)
			}
			w.WriteHeader(http.StatusCreated)
		}))
		prov := &GitLabProvider{Token: "t", BaseURL: server.URL}
		err := prov.ReportCheck(context.Background(), CheckRequest{
			RepoCloneURL: "https://gitlab.com/org/repo.git",
			SHA:          "abc",
			Name:         "n",
			State:        tc.in,
		})
		server.Close()
		if err != nil {
			t.Fatalf("ReportCheck(%s): %v", tc.in, err)
		}
	}

	// Guards: missing token/SHA/name are no-ops.
	prov := &GitLabProvider{Token: "t"}
	ctx := context.Background()
	for _, req := range []CheckRequest{
		{RepoCloneURL: "https://gitlab.com/org/repo.git", Name: "n"},
		{RepoCloneURL: "https://gitlab.com/org/repo.git", SHA: "abc"},
	} {
		if err := prov.ReportCheck(ctx, req); err != nil {
			t.Fatalf("guard should be a no-op: %v", err)
		}
	}
	if err := prov.ReportCheck(ctx, CheckRequest{RepoCloneURL: "https://gitlab.com/noowner", SHA: "a", Name: "n"}); err == nil {
		t.Fatal("expected owner/repo error")
	}
	if err := (&GitLabProvider{Token: "t", BaseURL: "://bad"}).ReportCheck(ctx, CheckRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git", SHA: "a", Name: "n",
	}); err == nil {
		t.Fatal("expected request construction error")
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer errServer.Close()
	if err := (&GitLabProvider{Token: "t", BaseURL: errServer.URL}).ReportCheck(ctx, CheckRequest{
		RepoCloneURL: "https://gitlab.com/org/repo.git", SHA: "a", Name: "n",
	}); err == nil {
		t.Fatal("expected API error")
	}
}
