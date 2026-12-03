package layout

import (
	"context"
	"math"
	"testing"
	"time"
)

func TestTierA_ManifestValidateErrors(t *testing.T) {
	valid := func() *Manifest {
		return &Manifest{Layout: Version, Shard: "ab"}
	}
	cases := []struct {
		name string
		m    *Manifest
	}{
		{"nil", nil},
		{"bad layout", &Manifest{Layout: "v9", Shard: "ab"}},
		{"bad shard", &Manifest{Layout: Version, Shard: "zz"}},
		{"empty pack id", &Manifest{Layout: Version, Shard: "ab", Packs: []PackRef{{ID: ""}}}},
		{"duplicate pack", &Manifest{Layout: Version, Shard: "ab", Packs: []PackRef{{ID: "a"}, {ID: "a"}}}},
		{"empty retired", &Manifest{Layout: Version, Shard: "ab", Retired: []RetiredPack{{PackRef: PackRef{ID: ""}}}}},
		{"retired also active", &Manifest{Layout: Version, Shard: "ab",
			Packs:   []PackRef{{ID: "a"}},
			Retired: []RetiredPack{{PackRef: PackRef{ID: "a"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.m.Validate(); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
}

func TestTierA_ManifestAccessors(t *testing.T) {
	var nilM *Manifest
	if nilM.Clone() != nil {
		t.Fatal("nil Clone should be nil")
	}
	if nilM.ActivePacks() != nil {
		t.Fatal("nil ActivePacks should be nil")
	}
	if nilM.ActivePackIDs() != nil {
		t.Fatal("nil ActivePackIDs should be nil")
	}

	m := NewManifest("ab")
	_ = m.AddPack(PackRef{ID: "b", Bytes: 2})
	_ = m.AddPack(PackRef{ID: "a", Bytes: 1})
	ids := m.ActivePackIDs()
	if len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Fatalf("ActivePackIDs = %v, want sorted [a b]", ids)
	}
	packs := m.ActivePacks()
	packs[0].ID = "mutated"
	if m.Packs[0].ID != "a" {
		t.Fatal("ActivePacks must return a copy")
	}

	// Empty retire list is a no-op.
	if got := m.Retire(nil, time.Now()); got != nil {
		t.Fatalf("Retire(nil) = %v", got)
	}

	// Retire unknown ids is idempotent.
	if got := m.Retire([]string{"missing"}, time.Now()); len(got) != 0 {
		t.Fatalf("Retire(unknown) = %v", got)
	}

	// Seal one pack; the other remains the writable pack.
	m.Seal("a")
	m.Seal("missing")
	if p, ok := m.UnsealedPack(); !ok || p.ID != "b" {
		t.Fatalf("UnsealedPack = %+v, %v", p, ok)
	}
	m.Seal("b")
	if _, ok := m.UnsealedPack(); ok {
		t.Fatal("expected no unsealed pack")
	}

	// AddPack rejects empty and duplicate ids.
	if err := m.AddPack(PackRef{ID: ""}); err == nil {
		t.Fatal("AddPack(empty) should fail")
	}
	if err := m.AddPack(PackRef{ID: "a"}); err == nil {
		t.Fatal("AddPack(duplicate) should fail")
	}
}

func TestTierA_ExpiredRetiredNegativeGrace(t *testing.T) {
	m := NewManifest("ab")
	_ = m.AddPack(PackRef{ID: "p1"})
	now := time.Unix(1000, 0)
	m.Retire([]string{"p1"}, now)
	// Negative grace is clamped to zero, so a pack retired at now is expired at now.
	ids := m.ExpiredRetired(now, -time.Hour)
	if len(ids) != 1 || ids[0] != "p1" {
		t.Fatalf("ExpiredRetired = %v", ids)
	}
	// Removing a nonexistent retired entry keeps the list intact.
	m.RemoveRetired("nope")
	if len(m.Retired) != 1 {
		t.Fatalf("RemoveRetired(nope) removed entry: %+v", m.Retired)
	}
}

func TestTierA_NewPackIDNegativeSeq(t *testing.T) {
	a := NewPackID(time.Unix(1, 0), -5)
	b := NewPackID(time.Unix(1, 0), 0)
	if a != b {
		t.Fatalf("negative seq should clamp to zero: %q != %q", a, b)
	}
}

func TestTierA_ValidateShardRejectsUpperAndTooLong(t *testing.T) {
	for _, shard := range []string{"AB", "a", "abc", "g0", ""} {
		if err := ValidateShard(shard); err == nil {
			t.Fatalf("ValidateShard(%q) should fail", shard)
		}
	}
	if err := ValidateShard("0f"); err != nil {
		t.Fatalf("ValidateShard(0f) = %v", err)
	}
}

func TestTierA_NormalizeDigestErrors(t *testing.T) {
	if _, err := NormalizeDigest("sha256:short"); err == nil {
		t.Fatal("expected length error")
	}
	bad := "sha256:" + string(make([]byte, 64))
	if _, err := NormalizeDigest(bad); err == nil {
		t.Fatal("expected non-hex error")
	}
}

func TestTierA_BatcherTakeAndOversizeFlush(t *testing.T) {
	now := time.Unix(500, 0)
	b := NewBatcherWithClock(BatchConfig{TargetBytes: 100, MaxObjects: 10}, func() time.Time { return now })
	d1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := b.Add(d1, 10); err != nil {
		t.Fatalf("Add: %v", err)
	}
	batch, ok := b.Take("aa")
	if !ok || batch.Shard != "aa" || len(batch.Blobs) != 1 {
		t.Fatalf("Take = %+v, %v", batch, ok)
	}
	if _, ok := b.Take("aa"); ok {
		t.Fatal("second Take should miss")
	}

	// A negative size is clamped to zero.
	d2 := "abbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := b.Add(d2, -100); err != nil {
		t.Fatalf("Add negative size: %v", err)
	}
	pending := b.PendingBytes()
	if pending != 0 {
		t.Fatalf("PendingBytes = %d, want 0", pending)
	}

	// Oversized blob flushes the builder for the same shard first.
	if _, err := b.Add(d1, 10); err != nil {
		t.Fatal(err)
	}
	out, err := b.Add(d1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("oversized add returned %d batches, want 2", len(out))
	}
}

func TestTierA_BatchValidateErrors(t *testing.T) {
	validDigest := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cases := []Batch{
		{Shard: "zz"},
		{Shard: "aa"},
		{Shard: "aa", Blobs: []PendingBlob{{Digest: "nothex", Size: 1}}},
		{Shard: "aa", Blobs: []PendingBlob{{Digest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Size: 1}}},
		{Shard: "aa", Blobs: []PendingBlob{{Digest: validDigest, Size: 2}}, Bytes: 1},
	}
	for i, batch := range cases {
		if err := batch.Validate(); err == nil {
			t.Fatalf("case %d: expected validation error", i)
		}
	}
	good := Batch{Shard: "aa", Blobs: []PendingBlob{{Digest: validDigest, Size: 2}}, Bytes: 2}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid batch rejected: %v", err)
	}
}

func TestTierA_BatcherDefaultsAndClock(t *testing.T) {
	b := NewBatcherWithClock(BatchConfig{}, nil)
	if b.cfg.TargetBytes != DefaultBatchConfig().TargetBytes {
		t.Fatalf("TargetBytes default = %d", b.cfg.TargetBytes)
	}
	if b.cfg.MaxObjects != DefaultBatchConfig().MaxObjects {
		t.Fatalf("MaxObjects default = %d", b.cfg.MaxObjects)
	}
	if b.cfg.FlushAfter != DefaultBatchConfig().FlushAfter {
		t.Fatalf("FlushAfter default = %v", b.cfg.FlushAfter)
	}
	if b.cfg.MaxShards != ShardCount {
		t.Fatalf("MaxShards default = %d", b.cfg.MaxShards)
	}
}

func TestTierA_CompactorDefaultsAndErrors(t *testing.T) {
	c := NewCompactorWithClock(nil, CompactionConfig{GracePeriod: -time.Second}, nil)
	def := DefaultCompactionConfig()
	if c.cfg.TargetBytes != def.TargetBytes || c.cfg.RetryLimit != def.RetryLimit {
		t.Fatalf("defaults not applied: %+v", c.cfg)
	}
	if c.cfg.GracePeriod != 0 {
		t.Fatalf("negative grace should clamp to 0, got %v", c.cfg.GracePeriod)
	}

	if _, err := c.Run(context.Background()); err == nil {
		t.Fatal("Run with nil store should error")
	}
	if _, err := c.RunShard(context.Background(), "aa"); err == nil {
		t.Fatal("RunShard with nil store should error")
	}

	// Bad shard validation.
	c2 := NewCompactor(newFakeStore(), CompactionConfig{})
	if _, err := c2.RunShard(context.Background(), "bad"); err == nil {
		t.Fatal("RunShard with bad shard should error")
	}
}

type failingStore struct {
	*fakeStore
	readErr   error
	delErr    error
	casErr    error
	statsErr  error
	rewriteEr error
}

func (f *failingStore) ReadManifest(ctx context.Context, shard string) (*Manifest, string, error) {
	if f.readErr != nil {
		return nil, "", f.readErr
	}
	return f.fakeStore.ReadManifest(ctx, shard)
}

func (f *failingStore) DeletePack(context.Context, string, string) error { return f.delErr }
func (f *failingStore) RewritePack(context.Context, string, string, []PackRef) (PackRef, error) {
	return PackRef{}, f.rewriteEr
}
func (f *failingStore) CompareAndSwap(context.Context, string, string, *Manifest) (string, error) {
	return "", f.casErr
}
func (f *failingStore) PackStats(context.Context, string, []PackRef) (map[string]PackStat, error) {
	return nil, f.statsErr
}

func TestTierA_CompactorRunShardErrorPaths(t *testing.T) {
	shard := "ab"

	// Generic read error.
	fs := &failingStore{fakeStore: newFakeStore(), readErr: context.DeadlineExceeded}
	c := NewCompactor(fs, CompactionConfig{})
	if _, err := c.RunShard(context.Background(), shard); err == nil {
		t.Fatal("expected read error")
	}

	// Stats provider error.
	fs2 := &failingStore{fakeStore: newFakeStore()}
	fs2.seed(t, shard, []PackRef{pack("p1", 10, true), pack("p2", 10, true), pack("p3", 10, true)})
	fs2.statsErr = context.Canceled
	c2 := NewCompactor(fs2, CompactionConfig{MaxPacksPerShard: 1})
	if _, err := c2.RunShard(context.Background(), shard); err == nil {
		t.Fatal("expected stats error")
	}

	// Rewrite error.
	fs3 := &failingStore{fakeStore: newFakeStore()}
	fs3.seed(t, shard, []PackRef{pack("p1", 10, true), pack("p2", 10, true), pack("p3", 10, true)})
	fs3.rewriteEr = context.DeadlineExceeded
	c3 := NewCompactor(fs3, CompactionConfig{MaxPacksPerShard: 1})
	if _, err := c3.RunShard(context.Background(), shard); err == nil {
		t.Fatal("expected rewrite error")
	}

	// Non-conflict CAS error.
	fs4 := &failingStore{fakeStore: newFakeStore(), casErr: context.DeadlineExceeded}
	fs4.seed(t, shard, []PackRef{pack("p1", 10, true), pack("p2", 10, true), pack("p3", 10, true)})
	c4 := NewCompactor(fs4, CompactionConfig{MaxPacksPerShard: 1})
	if _, err := c4.RunShard(context.Background(), shard); err == nil {
		t.Fatal("expected CAS error")
	}

	// Exhausted CAS retries.
	fs5 := &failingStore{fakeStore: newFakeStore(), casErr: ErrVersionConflict}
	fs5.seed(t, shard, []PackRef{pack("p1", 10, true), pack("p2", 10, true), pack("p3", 10, true)})
	c5 := NewCompactor(fs5, CompactionConfig{MaxPacksPerShard: 1, RetryLimit: 2})
	if _, err := c5.RunShard(context.Background(), shard); err == nil {
		t.Fatal("expected exhausted CAS error")
	}

	// DeletePack errors are tolerated during retired cleanup.
	fs6 := &failingStore{fakeStore: newFakeStore(), delErr: context.DeadlineExceeded}
	m := NewManifest(shard)
	_ = m.AddPack(PackRef{ID: "old"})
	m.Retire([]string{"old"}, time.Unix(0, 0))
	if _, err := fs6.ms.CompareAndSwap(context.Background(), shard, "", m); err != nil {
		t.Fatal(err)
	}
	c6 := NewCompactor(fs6, CompactionConfig{GracePeriod: 0})
	res, err := c6.RunShard(context.Background(), shard)
	if err != nil {
		t.Fatalf("RunShard with delete error should not fail: %v", err)
	}
	if len(res.Deleted) != 0 {
		t.Fatalf("deleted = %v, want none", res.Deleted)
	}
}

func TestTierA_CompactorDropPlan(t *testing.T) {
	shard := "ab"
	fs := newFakeStore()
	fs.seed(t, shard, []PackRef{pack("p1", 10, true), pack("p2", 10, true), pack("p3", 10, true)})
	fs.stats = map[string]PackStat{
		"p1": {PackRef: pack("p1", 10, true), LiveBytes: 0},
		"p2": {PackRef: pack("p2", 10, true), LiveBytes: 0},
		"p3": {PackRef: pack("p3", 10, true), LiveBytes: 0},
	}
	c := NewCompactor(fs, CompactionConfig{MaxPacksPerShard: 1})
	res, err := c.RunShard(context.Background(), shard)
	if err != nil {
		t.Fatalf("RunShard: %v", err)
	}
	if !res.PlanApplied || len(res.Retired) == 0 {
		t.Fatalf("drop plan not applied: %+v", res)
	}
	if len(fs.rewrites) != 0 {
		t.Fatalf("drop plan should not rewrite packs: %v", fs.rewrites)
	}
}

func TestTierA_CompactorRunClampsShardsAndBytes(t *testing.T) {
	fs := newFakeStore()
	// MaxShardsPerRun above ShardCount is clamped.
	c := NewCompactor(fs, CompactionConfig{MaxShardsPerRun: ShardCount * 2})
	res, err := c.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ShardsScanned != ShardCount {
		t.Fatalf("ShardsScanned = %d, want %d", res.ShardsScanned, ShardCount)
	}
}

func TestTierA_PackStatDeadRatio(t *testing.T) {
	if got := (PackStat{PackRef: PackRef{Bytes: 0}, LiveBytes: 0}).deadRatio(); got != 0 {
		t.Fatalf("zero-size deadRatio = %v", got)
	}
	if got := (PackStat{PackRef: PackRef{Bytes: 10}, LiveBytes: -1}).deadRatio(); got != 0 {
		t.Fatalf("negative live deadRatio = %v", got)
	}
	if got := (PackStat{PackRef: PackRef{Bytes: 10}, LiveBytes: 20}).deadRatio(); got != 0 {
		t.Fatalf("over-live deadRatio = %v", got)
	}
	if got := (PackStat{PackRef: PackRef{Bytes: 10}, LiveBytes: 5}).deadRatio(); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("deadRatio = %v, want 0.5", got)
	}
}

func TestTierA_PlanCompactionDefaultsAndNil(t *testing.T) {
	if _, ok := PlanCompaction(nil, nil, CompactionConfig{}, time.Now()); ok {
		t.Fatal("nil manifest should not plan")
	}
	m := NewManifest("ab")
	// Only an unsealed pack: nothing to compact.
	_ = m.AddPack(pack("p1", 10, false))
	if _, ok := PlanCompaction(m, nil, CompactionConfig{}, time.Now()); ok {
		t.Fatal("unsealed-only manifest should not plan")
	}
}

func TestTierA_MemoryManifestStoreErrors(t *testing.T) {
	s := NewMemoryManifestStore()
	if _, _, err := s.Read(context.Background(), "ab"); err == nil {
		t.Fatal("expected not found")
	}
	if _, err := s.CompareAndSwap(context.Background(), "ab", "", nil); err == nil {
		t.Fatal("nil manifest should error")
	}
	m := NewManifest("cd")
	if _, err := s.CompareAndSwap(context.Background(), "ab", "", m); err == nil {
		t.Fatal("shard mismatch should error")
	}
	if _, err := s.CompareAndSwap(context.Background(), "ab", "wrong", NewManifest("ab")); err == nil {
		t.Fatal("expected version conflict for missing manifest with etag")
	}
}
