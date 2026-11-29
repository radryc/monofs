package workspaceledger

import (
	"encoding/json"
	"errors"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
)

type fakeWAL struct {
	records [][]byte
	err     error
}

func (f *fakeWAL) InsertLedger(data []byte) error {
	f.records = append(f.records, append([]byte(nil), data...))
	return f.err
}

func seedLedger(t *testing.T, wal WALWriter) *Ledger {
	t.Helper()
	l := NewWithWAL(wal)
	l.InsertCommit(&pb.LocalCommit{LocalCommitId: "c1", WorkspaceId: "w1", PrincipalId: "p1", RepoStorageId: "r1", TimestampUnix: 100})
	l.InsertCommit(&pb.LocalCommit{LocalCommitId: "c2", WorkspaceId: "w2", PrincipalId: "p2", RepoStorageId: "r2", TimestampUnix: 200})
	l.InsertPushOutcome(&pb.PushOutcome{PushOutcomeId: "o1", JobId: "j1", WorkspaceId: "w1", RepoStorageId: "r1", Branch: "main", Status: "ok", TimestampUnix: 150})
	l.InsertPushOutcome(&pb.PushOutcome{PushOutcomeId: "o2", JobId: "j2", WorkspaceId: "w2", RepoStorageId: "r2", Branch: "dev", Status: "failed", TimestampUnix: 250})
	l.InsertRefreshEvent(&pb.RefreshEvent{RefreshEventId: "e1", WorkspaceId: "w1", RepoStorageId: "r1", TimestampUnix: 120})
	l.InsertRefreshEvent(&pb.RefreshEvent{RefreshEventId: "e2", WorkspaceId: "w2", RepoStorageId: "r2", TimestampUnix: 220})
	return l
}

func TestInsertWritesAndQueries(t *testing.T) {
	wal := &fakeWAL{}
	l := seedLedger(t, wal)

	if len(wal.records) != 6 {
		t.Fatalf("WAL records = %d, want 6", len(wal.records))
	}
	var rec ledgerRecord
	if err := json.Unmarshal(wal.records[0], &rec); err != nil {
		t.Fatalf("decode WAL record: %v", err)
	}
	if rec.Table != "local_commits" {
		t.Fatalf("WAL table = %q", rec.Table)
	}

	resp := l.Query(&pb.QueryLedgerRequest{})
	if len(resp.Commits) != 2 || len(resp.PushOutcomes) != 2 || len(resp.RefreshEvents) != 2 {
		t.Fatalf("all query = %+v", resp)
	}
	if resp.TotalMatches != 6 {
		t.Fatalf("TotalMatches = %d, want 6", resp.TotalMatches)
	}
}

func TestQueryKindFilters(t *testing.T) {
	l := seedLedger(t, nil)

	tests := []struct {
		kind      pb.LedgerResultKind
		commits   int
		outcomes  int
		refreshes int
	}{
		{pb.LedgerResultKind_LEDGER_RESULT_KIND_ALL, 2, 2, 2},
		{pb.LedgerResultKind_LEDGER_RESULT_KIND_UNSPECIFIED, 2, 2, 2},
		{pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY, 2, 0, 0},
		{pb.LedgerResultKind_LEDGER_RESULT_KIND_PUSH_OUTCOMES_ONLY, 0, 2, 0},
		{pb.LedgerResultKind_LEDGER_RESULT_KIND_REFRESH_EVENTS_ONLY, 0, 0, 2},
	}
	for _, tt := range tests {
		resp := l.Query(&pb.QueryLedgerRequest{ResultKind: tt.kind})
		if len(resp.Commits) != tt.commits || len(resp.PushOutcomes) != tt.outcomes || len(resp.RefreshEvents) != tt.refreshes {
			t.Fatalf("kind %v = %d/%d/%d, want %d/%d/%d", tt.kind, len(resp.Commits), len(resp.PushOutcomes), len(resp.RefreshEvents), tt.commits, tt.outcomes, tt.refreshes)
		}
	}
}

func TestQueryCommitFilters(t *testing.T) {
	l := seedLedger(t, nil)

	tests := []struct {
		name string
		req  *pb.QueryLedgerRequest
		want []string
	}{
		{"workspace", &pb.QueryLedgerRequest{WorkspaceId: "w1", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY}, []string{"c1"}},
		{"principal", &pb.QueryLedgerRequest{PrincipalId: "p2", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY}, []string{"c2"}},
		{"repo", &pb.QueryLedgerRequest{RepoStorageId: "r1", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY}, []string{"c1"}},
		{"commit id", &pb.QueryLedgerRequest{LocalCommitId: "c2", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY}, []string{"c2"}},
		{"after", &pb.QueryLedgerRequest{CreatedAfter: 150, ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY}, []string{"c2"}},
		{"before", &pb.QueryLedgerRequest{CreatedBefore: 150, ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY}, []string{"c1"}},
		{"range", &pb.QueryLedgerRequest{CreatedAfter: 100, CreatedBefore: 200, ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_COMMITS_ONLY}, []string{"c1", "c2"}},
	}
	for _, tt := range tests {
		resp := l.Query(tt.req)
		got := make([]string, len(resp.Commits))
		for i, c := range resp.Commits {
			got[i] = c.GetLocalCommitId()
		}
		if len(got) != len(tt.want) {
			t.Fatalf("%s: got %v, want %v", tt.name, got, tt.want)
		}
		for i := range tt.want {
			if got[i] != tt.want[i] {
				t.Fatalf("%s: got %v, want %v", tt.name, got, tt.want)
			}
		}
	}
}

func TestQueryOutcomeAndRefreshFilters(t *testing.T) {
	l := seedLedger(t, nil)

	outcomeTests := []struct {
		name string
		req  *pb.QueryLedgerRequest
		want []string
	}{
		{"job", &pb.QueryLedgerRequest{JobId: "j2", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_PUSH_OUTCOMES_ONLY}, []string{"o2"}},
		{"status", &pb.QueryLedgerRequest{PushStatus: "failed", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_PUSH_OUTCOMES_ONLY}, []string{"o2"}},
		{"branch", &pb.QueryLedgerRequest{Branch: "main", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_PUSH_OUTCOMES_ONLY}, []string{"o1"}},
		{"workspace", &pb.QueryLedgerRequest{WorkspaceId: "w1", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_PUSH_OUTCOMES_ONLY}, []string{"o1"}},
		{"repo", &pb.QueryLedgerRequest{RepoStorageId: "r2", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_PUSH_OUTCOMES_ONLY}, []string{"o2"}},
		{"time", &pb.QueryLedgerRequest{CreatedAfter: 200, ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_PUSH_OUTCOMES_ONLY}, []string{"o2"}},
	}
	for _, tt := range outcomeTests {
		resp := l.Query(tt.req)
		if len(resp.PushOutcomes) != len(tt.want) || (len(tt.want) > 0 && resp.PushOutcomes[0].GetPushOutcomeId() != tt.want[0]) {
			t.Fatalf("%s: got %+v, want %v", tt.name, resp.PushOutcomes, tt.want)
		}
	}

	refreshTests := []struct {
		name string
		req  *pb.QueryLedgerRequest
		want string
	}{
		{"workspace", &pb.QueryLedgerRequest{WorkspaceId: "w2", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_REFRESH_EVENTS_ONLY}, "e2"},
		{"repo", &pb.QueryLedgerRequest{RepoStorageId: "r1", ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_REFRESH_EVENTS_ONLY}, "e1"},
		{"after", &pb.QueryLedgerRequest{CreatedAfter: 200, ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_REFRESH_EVENTS_ONLY}, "e2"},
		{"before", &pb.QueryLedgerRequest{CreatedBefore: 200, ResultKind: pb.LedgerResultKind_LEDGER_RESULT_KIND_REFRESH_EVENTS_ONLY}, "e1"},
	}
	for _, tt := range refreshTests {
		resp := l.Query(tt.req)
		if len(resp.RefreshEvents) != 1 || resp.RefreshEvents[0].GetRefreshEventId() != tt.want {
			t.Fatalf("%s: got %+v, want %s", tt.name, resp.RefreshEvents, tt.want)
		}
	}
}

func TestQueryPagination(t *testing.T) {
	l := New()
	for i := 0; i < 5; i++ {
		l.InsertCommit(&pb.LocalCommit{LocalCommitId: "c"})
		l.InsertPushOutcome(&pb.PushOutcome{PushOutcomeId: "o"})
		l.InsertRefreshEvent(&pb.RefreshEvent{RefreshEventId: "e"})
	}

	resp := l.Query(&pb.QueryLedgerRequest{PageSize: 2})
	if resp.TotalMatches != 15 {
		t.Fatalf("TotalMatches = %d, want 15", resp.TotalMatches)
	}
	if len(resp.Commits) != 2 || len(resp.PushOutcomes) != 2 || len(resp.RefreshEvents) != 2 {
		t.Fatalf("page sizes = %d/%d/%d", len(resp.Commits), len(resp.PushOutcomes), len(resp.RefreshEvents))
	}

	// Non-positive page size falls back to the default and does not truncate.
	all := l.Query(&pb.QueryLedgerRequest{PageSize: 0})
	if len(all.Commits) != 5 {
		t.Fatalf("default page commits = %d, want 5", len(all.Commits))
	}
}

func TestReplayFromWAL(t *testing.T) {
	l := New()
	for _, rec := range []ledgerRecord{
		{Table: "local_commits", Data: mustMarshal(&pb.LocalCommit{LocalCommitId: "c1"})},
		{Table: "push_outcomes", Data: mustMarshal(&pb.PushOutcome{PushOutcomeId: "o1"})},
		{Table: "refresh_events", Data: mustMarshal(&pb.RefreshEvent{RefreshEventId: "e1"})},
		{Table: "unknown", Data: []byte(`{}`)},
	} {
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.ReplayFromWAL(data); err != nil {
			t.Fatalf("ReplayFromWAL(%s): %v", rec.Table, err)
		}
	}

	resp := l.Query(&pb.QueryLedgerRequest{})
	if len(resp.Commits) != 1 || len(resp.PushOutcomes) != 1 || len(resp.RefreshEvents) != 1 {
		t.Fatalf("replayed = %+v", resp)
	}

	if err := l.ReplayFromWAL([]byte("not json")); err == nil {
		t.Fatal("ReplayFromWAL accepted invalid JSON")
	}
	if err := l.ReplayFromWAL([]byte(`{"table":"local_commits","data":{"timestamp_unix":"bad"}}`)); err == nil {
		t.Fatal("ReplayFromWAL accepted a malformed commit payload")
	}
}

func TestNilLedgerWithoutWAL(t *testing.T) {
	l := New()
	l.InsertCommit(&pb.LocalCommit{LocalCommitId: "c1"})
	resp := l.Query(&pb.QueryLedgerRequest{})
	if len(resp.Commits) != 1 {
		t.Fatalf("commits = %d", len(resp.Commits))
	}
}

func TestFailingWALDoesNotBlockInserts(t *testing.T) {
	wal := &fakeWAL{err: errors.New("disk full")}
	l := NewWithWAL(wal)
	l.InsertCommit(&pb.LocalCommit{LocalCommitId: "c1"})
	if len(wal.records) != 1 {
		t.Fatalf("WAL records = %d", len(wal.records))
	}
	if resp := l.Query(&pb.QueryLedgerRequest{}); len(resp.Commits) != 1 {
		t.Fatalf("in-memory commit lost after WAL error: %+v", resp)
	}
}
