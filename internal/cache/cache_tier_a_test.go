package cache

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTierA_NewRejectsInvalidDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(file, nil); err == nil {
		t.Fatal("New with a regular file as dir should fail")
	}
}

func TestTierA_CacheKeyEmptyPath(t *testing.T) {
	cache, _ := setupTestCache(t)
	defer cache.Close()
	if got := string(cache.cacheKey("")); got != "/" {
		t.Fatalf("cacheKey(\"\") = %q, want /", got)
	}
	if got := string(cache.cacheKey("/x")); got != "/x" {
		t.Fatalf("cacheKey = %q", got)
	}

	// Empty paths share the "/" key for both buckets.
	if err := cache.PutAttr("", &AttrEntry{Ino: 1}); err != nil {
		t.Fatalf("PutAttr empty: %v", err)
	}
	if err := cache.PutDir("", []DirEntry{{Name: "f", Ino: 2}}); err != nil {
		t.Fatalf("PutDir empty: %v", err)
	}
	attr, err := cache.GetAttr("")
	if err != nil || attr.Ino != 1 {
		t.Fatalf("GetAttr empty = %+v, %v", attr, err)
	}
	entries, err := cache.GetDir("")
	if err != nil || len(entries) != 1 || entries[0].Name != "f" {
		t.Fatalf("GetDir empty = %+v, %v", entries, err)
	}
	cache.Invalidate("")
	if _, err := cache.GetAttr(""); err == nil {
		t.Fatal("empty path attr not invalidated")
	}
}

func TestTierA_InvalidatePrefix(t *testing.T) {
	cache, _ := setupTestCache(t)
	defer cache.Close()

	for _, p := range []string{"/repo/a", "/repo/b", "/repo2/c", "/other"} {
		if err := cache.PutAttr(p, &AttrEntry{Ino: 1}); err != nil {
			t.Fatal(err)
		}
		if err := cache.PutDir(p, []DirEntry{{Name: "x", Ino: 1}}); err != nil {
			t.Fatal(err)
		}
	}

	// "/repo/" matches /repo/a and /repo/b in both buckets.
	if got := cache.InvalidatePrefix("/repo/"); got != 4 {
		t.Fatalf("InvalidatePrefix = %d, want 4", got)
	}
	if _, err := cache.GetAttr("/repo/a"); err == nil {
		t.Fatal("/repo/a attr should be gone")
	}
	if _, err := cache.GetDir("/repo/b"); err == nil {
		t.Fatal("/repo/b dir should be gone")
	}
	if _, err := cache.GetAttr("/repo2/c"); err != nil {
		t.Fatalf("/repo2/c should be untouched: %v", err)
	}
	if _, err := cache.GetAttr("/other"); err != nil {
		t.Fatalf("/other should be untouched: %v", err)
	}

	// A prefix with no matches returns zero.
	if got := cache.InvalidatePrefix("/nothing-here"); got != 0 {
		t.Fatalf("InvalidatePrefix(no match) = %d", got)
	}
}

func TestTierA_PutAfterCloseReturnsError(t *testing.T) {
	cache, _ := setupTestCache(t)
	if err := cache.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := cache.PutAttr("/x", &AttrEntry{Ino: 1}); err == nil {
		t.Fatal("PutAttr after Close should fail")
	}
	if err := cache.PutDir("/x", []DirEntry{{Name: "y"}}); err == nil {
		t.Fatal("PutDir after Close should fail")
	}
}
