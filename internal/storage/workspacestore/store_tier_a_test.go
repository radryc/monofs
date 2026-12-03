package workspacestore

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/radryc/monofs/api/proto"
)

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func tierAConfig(dir string) StoreConfig {
	cfg := DefaultStoreConfig(dir)
	cfg.CompactionInterval = 24 * time.Hour
	cfg.CompactionSizeThreshold = 1 << 60
	return cfg
}

func tierAJob(id string) *pb.WorkspaceSyncJob {
	return &pb.WorkspaceSyncJob{JobId: id, WorkspaceId: "ws", CreatedAtUnix: 1}
}

func TestTierA_NewStateDirErrors(t *testing.T) {
	// StateDir is a regular file: MkdirAll fails.
	root := t.TempDir()
	file := filepath.Join(root, "state")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(tierAConfig(file), nil); err == nil {
		t.Fatal("New with file StateDir should fail")
	}

	// The WAL directory is a regular file: newWALWriter fails.
	state := filepath.Join(root, "state2")
	if err := os.MkdirAll(state, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "wal"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(tierAConfig(state), nil); err == nil {
		t.Fatal("New with file WAL path should fail")
	}

	// checkpoint.json is a directory: loadCheckpoint returns a read error.
	state3 := filepath.Join(root, "state3")
	if err := os.MkdirAll(filepath.Join(state3, "checkpoints", "checkpoint.json"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := New(tierAConfig(state3), nil); err == nil {
		t.Fatal("New with unreadable checkpoint should fail")
	}

	// A corrupt checkpoint is ignored, not fatal.
	state4 := filepath.Join(root, "state4")
	if err := os.MkdirAll(filepath.Join(state4, "checkpoints"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state4, "checkpoints", "checkpoint.json"), []byte("{bad"), 0644); err != nil {
		t.Fatal(err)
	}
	s4, err := New(tierAConfig(state4), nil)
	if err != nil {
		t.Fatalf("corrupt checkpoint should not fail New: %v", err)
	}
	s4.Close()

	// A checkpoint pointing at a missing snapshot fails recovery.
	state5 := filepath.Join(root, "state5")
	if err := os.MkdirAll(filepath.Join(state5, "checkpoints"), 0755); err != nil {
		t.Fatal(err)
	}
	chk := Checkpoint{LastCompactedSeq: 3, SnapshotFile: "missing.json"}
	data, _ := json.Marshal(chk)
	if err := os.WriteFile(filepath.Join(state5, "checkpoints", "checkpoint.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(tierAConfig(state5), nil); err == nil {
		t.Fatal("New with missing snapshot should fail")
	}
}

func TestTierA_GetJobAndWALErrors(t *testing.T) {
	s, err := New(tierAConfig(t.TempDir()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if got := s.GetJob("missing"); got != nil {
		t.Fatalf("GetJob(missing) = %v", got)
	}
	if err := s.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	got := s.GetJob("j1")
	if got == nil || got.JobId != "j1" {
		t.Fatalf("GetJob = %v", got)
	}
	// Mutating the returned job must not change the store.
	got.JobId = "mutated"
	if s.GetJob("j1").JobId != "j1" {
		t.Fatal("GetJob returned an aliased entry")
	}

	// InsertLedger rejects invalid JSON because WALEntry.Data is a RawMessage.
	if err := s.InsertLedger([]byte("not json")); err == nil {
		t.Fatal("InsertLedger with invalid JSON should fail")
	}

	// Closing the WAL makes subsequent appends fail.
	s.wal.Close()
	if err := s.UpsertJob(tierAJob("j2")); err == nil {
		t.Fatal("UpsertJob after WAL close should fail")
	}
	if err := s.UpsertBundle(&BundleMetadata{BundleID: "b1"}); err == nil {
		t.Fatal("UpsertBundle after WAL close should fail")
	}
	if err := s.InsertAudit(&AuditEvent{WorkspaceID: "ws"}); err == nil {
		t.Fatal("InsertAudit after WAL close should fail")
	}
	if err := s.InsertLedger([]byte(`{"x":1}`)); err == nil {
		t.Fatal("InsertLedger after WAL close should fail")
	}
}

func TestTierA_ReplayLedgerAndAuditCopies(t *testing.T) {
	s, err := New(tierAConfig(t.TempDir()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.InsertLedger([]byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLedger([]byte(`{"a":2}`)); err != nil {
		t.Fatal(err)
	}
	var seen [][]byte
	err = s.ReplayLedgerEntries(func(entry []byte) error {
		seen = append(seen, entry)
		return nil
	})
	if err != nil || len(seen) != 2 {
		t.Fatalf("ReplayLedgerEntries = %d entries, %v", len(seen), err)
	}
	boom := errors.New("boom")
	if err := s.ReplayLedgerEntries(func([]byte) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("ReplayLedgerEntries error = %v", err)
	}

	if err := s.InsertAudit(&AuditEvent{WorkspaceID: "ws", Seq: 99}); err != nil {
		t.Fatal(err)
	}
	events := s.ListAuditEvents()
	if len(events) != 1 || events[0].Seq == 99 {
		t.Fatalf("ListAuditEvents = %+v", events)
	}
	events[0].WorkspaceID = "mutated"
	if s.ListAuditEvents()[0].WorkspaceID != "ws" {
		t.Fatal("ListAuditEvents returned aliased events")
	}
}

func TestTierA_CompactAndReload(t *testing.T) {
	dir := t.TempDir()
	cfg := tierAConfig(dir)
	cfg.CompactionSizeThreshold = 1 // compact on every call
	s, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertBundle(&BundleMetadata{BundleID: "b1", LocalCommitIDs: []string{"c1"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertAudit(&AuditEvent{WorkspaceID: "ws"}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLedger([]byte(`{"l":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.compact(); err != nil {
		t.Fatalf("compact: %v", err)
	}
	chkData, err := os.ReadFile(filepath.Join(dir, "checkpoints", "checkpoint.json"))
	if err != nil {
		t.Fatalf("checkpoint not written: %v", err)
	}
	var chk Checkpoint
	if err := json.Unmarshal(chkData, &chk); err != nil || chk.LastCompactedSeq == 0 {
		t.Fatalf("checkpoint = %+v, %v", chk, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "checkpoints", chk.SnapshotFile)); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}
	s.Close()

	// Reopen from the snapshot.
	s2, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if s2.JobCount() != 1 {
		t.Fatalf("JobCount after reload = %d", s2.JobCount())
	}
	if b := s2.GetBundle("b1"); b == nil || len(b.LocalCommitIDs) != 1 {
		t.Fatalf("bundle after reload = %+v", b)
	}
	if len(s2.ListAuditEvents()) != 1 {
		t.Fatalf("audit events after reload = %d", len(s2.ListAuditEvents()))
	}
	var ledger int
	if err := s2.ReplayLedgerEntries(func([]byte) error { ledger++; return nil }); err != nil || ledger != 1 {
		t.Fatalf("ledger after reload = %d, %v", ledger, err)
	}
}

func TestTierA_CompactErrorPaths(t *testing.T) {
	// compaction below the size threshold is a no-op.
	dir := t.TempDir()
	cfg := tierAConfig(dir)
	cfg.CompactionSizeThreshold = 1 << 60
	s, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	if err := s.compact(); err != nil {
		t.Fatalf("no-op compact: %v", err)
	}
	s.Close()

	// checkpoint dir cannot be created because a file occupies the path.
	dir2 := t.TempDir()
	cfg2 := tierAConfig(dir2)
	cfg2.CompactionSizeThreshold = 1
	s2, err := New(cfg2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "checkpoints"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := s2.compact(); err == nil {
		t.Fatal("compact should fail when checkpoint dir is a file")
	}

	// snapshot temp path is a directory: writeSnapshot fails.
	dir3 := t.TempDir()
	cfg3 := tierAConfig(dir3)
	cfg3.CompactionSizeThreshold = 1
	s3, err := New(cfg3, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if err := s3.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	s3.mu.RLock()
	seq := s3.nextSeq - 1
	s3.mu.RUnlock()
	tmpSnapshot := filepath.Join(dir3, "checkpoints", snapshotName(seq)+".tmp")
	if err := os.MkdirAll(tmpSnapshot, 0755); err != nil {
		t.Fatal(err)
	}
	if err := s3.compact(); err == nil {
		t.Fatal("compact should fail when snapshot temp path is a directory")
	}
}

func snapshotName(seq uint64) string {
	return "snapshot-" + leftPad20(seq) + ".json"
}

func leftPad20(v uint64) string {
	const digits = "00000000000000000000"
	s := ""
	for v > 0 {
		s = string(rune('0'+v%10)) + s
		v /= 10
	}
	if len(s) >= 20 {
		return s
	}
	return digits[:20-len(s)] + s
}

func TestTierA_LoadSnapshotErrors(t *testing.T) {
	dir := t.TempDir()
	checkpoints := filepath.Join(dir, "checkpoints")
	if err := os.MkdirAll(checkpoints, 0755); err != nil {
		t.Fatal(err)
	}

	// Unsupported snapshot version.
	writeSnapshotFile := func(name, body string) {
		if err := os.WriteFile(filepath.Join(checkpoints, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeSnapshotFile("v2.json", `{"version":2,"checkpoint_seq":1}`)
	writeCheckpointFile(t, checkpoints, Checkpoint{LastCompactedSeq: 1, SnapshotFile: "v2.json"})
	s := &Store{cfg: tierAConfig(dir), logger: newTestLogger(), nextSeq: 1}
	if err := s.loadCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if err := s.loadSnapshot(); err == nil {
		t.Fatal("unsupported snapshot version should fail")
	}

	// Corrupt job entries are skipped; snapshot metadata still loads.
	writeSnapshotFile("good.json", `{"version":1,"checkpoint_seq":5,"jobs":[{"data":"bm90IGpzb24="}],"bundles":[{"bundle_id":"b1","local_commit_ids":["c1"]}],"audit_events":[{"workspace_id":"ws"}],"ledger_entries":["e30="]}`)
	writeCheckpointFile(t, checkpoints, Checkpoint{LastCompactedSeq: 5, SnapshotFile: "good.json"})
	s2 := &Store{cfg: tierAConfig(dir), logger: newTestLogger(), nextSeq: 1}
	if err := s2.loadCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if err := s2.loadSnapshot(); err != nil {
		t.Fatalf("loadSnapshot: %v", err)
	}
	if s2.JobCount() != 0 {
		t.Fatalf("corrupt job should be skipped, got %d", s2.JobCount())
	}
	if s2.nextSeq != 6 {
		t.Fatalf("nextSeq = %d, want 6", s2.nextSeq)
	}
	if b := s2.GetBundle("b1"); b == nil || len(b.LocalCommitIDs) != 1 {
		t.Fatalf("bundle = %+v", b)
	}
	if len(s2.ListAuditEvents()) != 1 || len(s2.ledgerEntries) != 1 {
		t.Fatalf("audit=%d ledger=%d", len(s2.ListAuditEvents()), len(s2.ledgerEntries))
	}
}

func writeCheckpointFile(t *testing.T, dir string, chk Checkpoint) {
	t.Helper()
	data, err := json.Marshal(chk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestTierA_RecoverSkipsMalformedEntries(t *testing.T) {
	dir := t.TempDir()
	cfg := tierAConfig(dir)
	s, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.wal.Close()

	// Raw lines so the WALEntry itself is valid JSON while its Data is not a
	// valid payload for the declared kind.
	lines := []string{
		`{"seq":1,"ts":"2026-01-01T00:00:00Z","op":"UPSERT","kind":"JOB","data":123}`,
		`{"seq":2,"ts":"2026-01-01T00:00:00Z","op":"UPSERT","kind":"BUNDLE","data":123}`,
		`{"seq":3,"ts":"2026-01-01T00:00:00Z","op":"INSERT","kind":"AUDIT","data":123}`,
		`{"seq":4,"ts":"2026-01-01T00:00:00Z","op":"INSERT","kind":"JOB","data":{}}`,
		`{"seq":5,"ts":"2026-01-01T00:00:00Z","op":"UPSERT","kind":"LEDGER","data":{}}`,
		`{"seq":6,"ts":"2026-01-01T00:00:00Z","op":"INSERT","kind":"LEDGER","data":[1,2]}`,
	}
	f, err := os.OpenFile(filepath.Join(dir, "wal", "wal-000001.log"), os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	f.Close()

	s2, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	defer s2.Close()
	if s2.JobCount() != 0 || len(s2.bundles) != 0 || len(s2.auditEvents) != 0 {
		t.Fatalf("malformed entries not skipped: jobs=%d bundles=%d audit=%d", s2.JobCount(), len(s2.bundles), len(s2.auditEvents))
	}
	if len(s2.ledgerEntries) != 1 {
		t.Fatalf("ledger entries = %d, want 1", len(s2.ledgerEntries))
	}
	if s2.nextSeq != 7 {
		t.Fatalf("nextSeq = %d, want 7", s2.nextSeq)
	}
}

func TestTierA_WALRotation(t *testing.T) {
	dir := t.TempDir()
	w, err := newWALWriter(dir, newTestLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Force the next append to rotate.
	w.mu.Lock()
	w.segmentSize = maxSegmentSize
	w.mu.Unlock()
	if err := w.Append(WALEntry{Seq: 1, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)}); err != nil {
		t.Fatalf("Append with rotation: %v", err)
	}
	if w.segmentIdx != 2 {
		t.Fatalf("segmentIdx = %d, want 2", w.segmentIdx)
	}
	if segs := w.listSegments(); len(segs) != 2 {
		t.Fatalf("segments = %v", segs)
	}

	// Non-numeric segment names are ignored.
	if err := os.WriteFile(filepath.Join(dir, "wal", "wal-abc.log"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wal", "other-000001.log"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if segs := w.listSegments(); len(segs) != 2 {
		t.Fatalf("segments after junk = %v", segs)
	}

	// Rotation failure surfaces as an append error.
	w2dir := t.TempDir()
	w2, err := newWALWriter(w2dir, newTestLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	if err := os.RemoveAll(filepath.Join(w2dir, "wal")); err != nil {
		t.Fatal(err)
	}
	w2.mu.Lock()
	w2.segmentSize = maxSegmentSize
	w2.mu.Unlock()
	if err := w2.Append(WALEntry{Seq: 1, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("Append should fail when rotation cannot open a new segment")
	}
}

func TestTierA_WALReplayAndDeleteErrors(t *testing.T) {
	dir := t.TempDir()
	w, err := newWALWriter(dir, newTestLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Two live segments.
	if err := w.Append(WALEntry{Seq: 1, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.segmentSize = maxSegmentSize
	w.mu.Unlock()
	if err := w.Append(WALEntry{Seq: 2, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}

	entries, err := w.ReplayEntries(0)
	if err != nil || len(entries) != 2 {
		t.Fatalf("ReplayEntries = %d, %v", len(entries), err)
	}
	entries, err = w.ReplayEntries(1)
	if err != nil || len(entries) != 1 || entries[0].Seq != 2 {
		t.Fatalf("ReplayEntries(above=1) = %+v, %v", entries, err)
	}

	// A non-recoverable read error aborts replay. As a non-root user an
	// unreadable segment file reproduces this deterministically.
	seg1 := filepath.Join(dir, "wal", "wal-000001.log")
	if err := os.Chmod(seg1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReplayEntries(0); err == nil {
		t.Fatal("replay of an unreadable segment should fail")
	}
	if err := os.Chmod(seg1, 0644); err != nil {
		t.Fatal(err)
	}

	// DeleteSegmentsBelow removes fully compacted non-active segments and
	// skips the active one.
	if err := w.DeleteSegmentsBelow(10); err != nil {
		t.Fatalf("DeleteSegmentsBelow: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wal", "wal-000001.log")); !os.IsNotExist(err) {
		t.Fatalf("segment 1 should be deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wal", "wal-000002.log")); err != nil {
		t.Fatalf("active segment should remain: %v", err)
	}

	if !isScannerRecoverable(bufio.ErrTooLong) || !isScannerRecoverable(bufio.ErrFinalToken) {
		t.Fatal("bufio sentinel errors should be recoverable")
	}
	if isScannerRecoverable(errors.New("other")) {
		t.Fatal("unrelated errors are not recoverable")
	}

	// A segment that still contains an entry above the cutoff is retained.
	dir2 := t.TempDir()
	w2, err := newWALWriter(dir2, newTestLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	_ = w2.Append(WALEntry{Seq: 1, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)})
	_ = w2.Append(WALEntry{Seq: 100, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)})
	if err := w2.DeleteSegmentsBelow(5); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir2, "wal", "wal-000001.log")); err != nil {
		t.Fatalf("segment with a newer entry should remain: %v", err)
	}

	// Closing twice is safe.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTierA_MemoryOnlyUpserts(t *testing.T) {
	s, err := New(StoreConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertBundle(&BundleMetadata{BundleID: "b1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertAudit(&AuditEvent{WorkspaceID: "ws"}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLedger([]byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.compact(); err != nil {
		t.Fatalf("compact without WAL = %v", err)
	}
	if got := s.statePath(); got != "" {
		t.Fatalf("statePath() = %q", got)
	}
}

func TestTierA_NewLoadsSnapshotAtStartup(t *testing.T) {
	dir := t.TempDir()
	checkpoints := filepath.Join(dir, "checkpoints")
	if err := os.MkdirAll(checkpoints, 0755); err != nil {
		t.Fatal(err)
	}
	// Checkpoint without an explicit snapshot file: the default name is used.
	snapshot := `{"version":1,"checkpoint_seq":9,"jobs":[],"bundles":[{"bundle_id":"b1"}],"audit_events":[],"ledger_entries":[]}`
	if err := os.WriteFile(filepath.Join(checkpoints, "snapshot-00000000000000000009.json"), []byte(snapshot), 0644); err != nil {
		t.Fatal(err)
	}
	writeCheckpointFile(t, checkpoints, Checkpoint{LastCompactedSeq: 9})

	s, err := New(tierAConfig(dir), nil)
	if err != nil {
		t.Fatalf("New with snapshot: %v", err)
	}
	defer s.Close()
	if s.nextSeq != 10 {
		t.Fatalf("nextSeq = %d, want 10", s.nextSeq)
	}
	if b := s.GetBundle("b1"); b == nil {
		t.Fatal("snapshot bundle not loaded")
	}
}

func TestTierA_NewRecoverReplayError(t *testing.T) {
	dir := t.TempDir()
	// Build two segments so the unreadable one is not the active segment.
	cfg := tierAConfig(dir)
	s, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	s.wal.mu.Lock()
	s.wal.segmentSize = maxSegmentSize
	s.wal.mu.Unlock()
	if err := s.UpsertJob(tierAJob("j2")); err != nil {
		t.Fatal(err)
	}
	s.Close()

	seg1 := filepath.Join(dir, "wal", "wal-000001.log")
	if err := os.Chmod(seg1, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(seg1, 0644)
	if _, err := New(cfg, nil); err == nil {
		t.Fatal("New should fail when a WAL segment cannot be replayed")
	}
}

func TestTierA_CompactLoopTicksAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultStoreConfig(dir)
	cfg.CompactionInterval = 5 * time.Millisecond
	cfg.CompactionSizeThreshold = 1
	s, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "checkpoints", "checkpoint.json")); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(dir, "checkpoints", "checkpoint.json")); err != nil {
		t.Fatalf("compaction loop did not checkpoint: %v", err)
	}
	s.Close()

	// A zero interval defaults inside compactLoop.
	s2, err := New(StoreConfig{CompactionInterval: 0}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s2.Close()
}

func TestTierA_CompactEmptyAndRenameErrors(t *testing.T) {
	// A store with a WAL but no entries cannot checkpoint.
	dir := t.TempDir()
	cfg := tierAConfig(dir)
	cfg.CompactionSizeThreshold = 0
	s, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.compact(); err != nil {
		t.Fatalf("empty compact: %v", err)
	}
	s.Close()

	// Snapshot rename fails when the target name is a directory.
	dir2 := t.TempDir()
	cfg2 := tierAConfig(dir2)
	cfg2.CompactionSizeThreshold = 1
	s2, err := New(cfg2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	s2.mu.RLock()
	seq := s2.nextSeq - 1
	s2.mu.RUnlock()
	if err := os.MkdirAll(filepath.Join(dir2, "checkpoints", snapshotName(seq)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := s2.compact(); err == nil {
		t.Fatal("compact should fail when the snapshot target is a directory")
	}

	// Checkpoint rename fails when checkpoint.json is a directory.
	dir3 := t.TempDir()
	cfg3 := tierAConfig(dir3)
	cfg3.CompactionSizeThreshold = 1
	s3, err := New(cfg3, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if err := s3.UpsertJob(tierAJob("j1")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir3, "checkpoints", "checkpoint.json", "child"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := s3.compact(); err == nil {
		t.Fatal("compact should fail when checkpoint.json is a directory")
	}
}

func TestTierA_LoadSnapshotNoCheckpoint(t *testing.T) {
	s := &Store{cfg: tierAConfig(t.TempDir()), logger: newTestLogger(), nextSeq: 1}
	if err := s.loadSnapshot(); err != nil {
		t.Fatalf("loadSnapshot without checkpoint: %v", err)
	}
	// A zero last-compacted sequence is treated as no snapshot.
	s.checkpoint = &Checkpoint{LastCompactedSeq: 0}
	if err := s.loadSnapshot(); err != nil {
		t.Fatalf("loadSnapshot with zero seq: %v", err)
	}
}

func TestTierA_CleanupOldSnapshotsErrors(t *testing.T) {
	// An invalid glob pattern is logged and ignored.
	s := &Store{cfg: StoreConfig{StateDir: "["}, logger: newTestLogger()}
	s.cleanupOldSnapshots("none")

	// An old snapshot that is a non-empty directory cannot be removed.
	dir := t.TempDir()
	checkpoints := filepath.Join(dir, "checkpoints")
	oldDir := filepath.Join(checkpoints, "snapshot-00000000000000000099.json")
	if err := os.MkdirAll(filepath.Join(oldDir, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	s2 := &Store{cfg: StoreConfig{StateDir: dir}, logger: newTestLogger()}
	s2.cleanupOldSnapshots("snapshot-00000000000000000098.json")
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("non-empty snapshot dir should remain: %v", err)
	}
}

func TestTierA_WALInitAndListingErrors(t *testing.T) {
	// The segment path is a directory: openSegment at init fails.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "wal", "wal-000001.log"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := newWALWriter(dir, newTestLogger(), false); err == nil {
		t.Fatal("newWALWriter should fail when the segment path is a directory")
	}

	// listSegments tolerates a missing directory and skips subdirectories.
	w := &walWriter{dir: filepath.Join(t.TempDir(), "missing"), logger: newTestLogger()}
	if segs := w.listSegments(); segs != nil {
		t.Fatalf("listSegments on missing dir = %v", segs)
	}
	dir2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir2, "wal", "wal-000001.log"), 0755); err != nil {
		t.Fatal(err)
	}
	w2 := &walWriter{dir: filepath.Join(dir2, "wal"), logger: newTestLogger()}
	if segs := w2.listSegments(); len(segs) != 0 {
		t.Fatalf("listSegments should skip directories: %v", segs)
	}
}

func TestTierA_DeleteSegmentsBelowErrorPaths(t *testing.T) {
	dir := t.TempDir()
	w, err := newWALWriter(dir, newTestLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_ = w.Append(WALEntry{Seq: 1, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)})
	_ = w.Append(WALEntry{Seq: 100, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)})
	w.mu.Lock()
	w.segmentSize = maxSegmentSize
	w.mu.Unlock()
	_ = w.Append(WALEntry{Seq: 200, Op: OpInsert, Kind: KindLedger, Data: json.RawMessage(`{}`)})

	// The first segment holds an entry above the cutoff and is retained.
	if err := w.DeleteSegmentsBelow(5); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wal", "wal-000001.log")); err != nil {
		t.Fatalf("segment with a newer entry should remain: %v", err)
	}

	// An empty line is skipped by the reader.
	seg := filepath.Join(dir, "wal", "wal-000001.log")
	f, err := os.OpenFile(seg, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("\n")
	f.Close()
	entries, err := readSegmentEntries(seg)
	if err != nil || len(entries) != 2 {
		t.Fatalf("readSegmentEntries = %d, %v", len(entries), err)
	}

	// A scanner error on a directory surfaces from readSegmentEntries.
	if _, err := readSegmentEntries(filepath.Join(dir, "wal")); err == nil {
		t.Fatal("reading the WAL directory as a segment should fail")
	}

	// Unreadable non-active segments are skipped.
	_ = os.Chmod(seg, 0)
	if err := w.DeleteSegmentsBelow(1000); err != nil {
		t.Fatalf("unreadable segment should be skipped: %v", err)
	}
	_ = os.Chmod(seg, 0644)

	// Removal errors are logged, not returned.
	_ = w.DeleteSegmentsBelow(1000) // segment still has seq 100 <= 1000, so removal is attempted
	if err := os.Chmod(filepath.Join(dir, "wal"), 0555); err != nil {
		t.Fatal(err)
	}
	if err := w.DeleteSegmentsBelow(1000); err != nil {
		t.Fatalf("removal failure should not be returned: %v", err)
	}
	_ = os.Chmod(filepath.Join(dir, "wal"), 0755)
}
