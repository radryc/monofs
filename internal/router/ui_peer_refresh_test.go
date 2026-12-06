package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMergePeerRepositoriesMergesWatcherState(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MonoFS-Peer-Merge") != "1" {
			t.Errorf("peer request missing merge header")
		}
		if r.Header.Get("Cookie") != "kestrel_session=test" {
			t.Errorf("peer request missing session cookie: %q", r.Header.Get("Cookie"))
		}
		_ = json.NewEncoder(w).Encode(RepositoriesData{Repositories: []map[string]any{{
			"storage_id":  "sid",
			"files_count": 12.0,
			"refresh": map[string]any{
				"last_probed_at":    1700000000.0,
				"last_probe_status": "advanced",
				"last_probe_error":  "",
				"last_change_at":    1699999990.0,
				"changes_total":     4.0,
				"reingests_total":   3.0,
				"next_probe_at":     1700000600.0,
			},
		}}})
	}))
	defer peer.Close()

	r := &Router{config: RouterConfig{PeerRouters: []RouterPeer{{Name: "peer", URL: peer.URL}}}}
	data := &RepositoriesData{Repositories: []map[string]any{{
		"storage_id":  "sid",
		"files_count": 1.0,
		"refresh": map[string]any{
			"last_probed_at":    0.0,
			"last_probe_status": "",
			"last_probe_error":  "",
			"last_change_at":    0.0,
			"changes_total":     0.0,
			"reingests_total":   0.0,
			"next_probe_at":     0.0,
		},
	}}}
	req := httptest.NewRequest(http.MethodGet, "/api/repositories", nil)
	req.AddCookie(&http.Cookie{Name: "kestrel_session", Value: "test"})
	r.mergePeerRepositories(req, data)

	local := data.Repositories[0]
	if got := local["files_count"].(float64); got != 12 {
		t.Fatalf("files_count = %v", got)
	}
	refresh, ok := local["refresh"].(map[string]any)
	if !ok {
		t.Fatalf("refresh = %T", local["refresh"])
	}
	if int64Value(refresh["last_probed_at"]) != 1700000000 {
		t.Fatalf("last_probed_at = %v", refresh["last_probed_at"])
	}
	if refresh["last_probe_status"] != "advanced" {
		t.Fatalf("status = %v", refresh["last_probe_status"])
	}
	if int64Value(refresh["changes_total"]) != 4 || int64Value(refresh["reingests_total"]) != 3 {
		t.Fatalf("counters = %+v", refresh)
	}
	if int64Value(refresh["next_probe_at"]) != 1700000600 {
		t.Fatalf("next_probe_at = %v", refresh["next_probe_at"])
	}
}

func TestMergePeerRepositoriesAppendsPeerOnlyRepos(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(RepositoriesData{Repositories: []map[string]any{{
			"storage_id":  "peer-only",
			"files_count": 2.0,
		}}})
	}))
	defer peer.Close()

	r := &Router{config: RouterConfig{PeerRouters: []RouterPeer{{Name: "peer", URL: peer.URL}}}}
	data := &RepositoriesData{}
	r.mergePeerRepositories(httptest.NewRequest(http.MethodGet, "/api/repositories", nil), data)
	if len(data.Repositories) != 1 || data.Repositories[0]["storage_id"] != "peer-only" {
		t.Fatalf("repositories = %+v", data.Repositories)
	}
}

func TestMergePeerRepositoriesSkipsWhenMarked(t *testing.T) {
	r := &Router{config: RouterConfig{PeerRouters: []RouterPeer{{Name: "peer", URL: "http://should-not-be-called.invalid"}}}}
	data := &RepositoriesData{Repositories: []map[string]any{{"storage_id": "sid"}}}
	req := httptest.NewRequest(http.MethodGet, "/api/repositories", nil)
	req.Header.Set("X-MonoFS-Peer-Merge", "1")
	r.mergePeerRepositories(req, data)
	if len(data.Repositories) != 1 {
		t.Fatalf("data = %+v", data)
	}
}

func TestMergeRefresh(t *testing.T) {
	if got := mergeRefresh(nil, map[string]any{"a": 1}); got["a"] != 1 {
		t.Fatalf("nil local = %+v", got)
	}
	if got := mergeRefresh(map[string]any{"a": 1}, nil); got["a"] != 1 {
		t.Fatalf("nil peer = %+v", got)
	}

	local := map[string]any{
		"last_probed_at":    200.0,
		"last_probe_status": "unchanged",
		"changes_total":     5.0,
		"reingests_total":   1.0,
		"next_probe_at":     260.0,
	}
	peer := map[string]any{
		"last_probed_at":    100.0,
		"last_probe_status": "advanced",
		"changes_total":     2.0,
		"reingests_total":   7.0,
		"next_probe_at":     160.0,
	}
	got := mergeRefresh(local, peer)
	if got["last_probe_status"] != "unchanged" {
		t.Fatalf("older peer overwrote status: %+v", got)
	}
	if int64Value(got["changes_total"]) != 5 || int64Value(got["reingests_total"]) != 7 {
		t.Fatalf("counters = %+v", got)
	}

	empty := map[string]any{"last_probed_at": 0.0, "last_probe_status": ""}
	got = mergeRefresh(empty, peer)
	if got["last_probe_status"] != "advanced" || int64Value(got["next_probe_at"]) != 160 {
		t.Fatalf("empty local = %+v", got)
	}
}
