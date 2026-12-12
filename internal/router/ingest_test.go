// Package router provides tests for ingestion functionality.
package router

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	pb "github.com/radryc/monofs/api/proto"
	"github.com/radryc/monofs/internal/sharding"
	"github.com/radryc/monofs/internal/storage"
)

// TestNormalizeIngestionType verifies protobuf enum names are mapped to
// storage backend identifiers, including the file backend that previously
// fell through as "ingestion_file".
func TestNormalizeIngestionType(t *testing.T) {
	tests := []struct {
		name string
		in   pb.IngestionType
		want storage.IngestionType
	}{
		{name: "git", in: pb.IngestionType_INGESTION_GIT, want: storage.IngestionTypeGit},
		{name: "s3", in: pb.IngestionType_INGESTION_S3, want: storage.IngestionTypeS3},
		{name: "file", in: pb.IngestionType_INGESTION_FILE, want: storage.IngestionTypeFile},
		{name: "guardian", in: pb.IngestionType_INGESTION_GUARDIAN, want: storage.IngestionTypeGit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeIngestionType(tt.in); got != tt.want {
				t.Fatalf("normalizeIngestionType(%s) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestGenerateStorageID verifies storage ID generation from display paths.
func TestGenerateStorageID(t *testing.T) {
	tests := []struct {
		name        string
		displayPath string
	}{
		{
			name:        "simple repo",
			displayPath: "myrepo",
		},
		{
			name:        "github path",
			displayPath: "github.com/owner/repo",
		},
		{
			name:        "gitlab path",
			displayPath: "gitlab.com/org/project",
		},
		{
			name:        "nested path",
			displayPath: "a/b/c/d",
		},
		{
			name:        "single char",
			displayPath: "x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storageID := sharding.GenerateStorageID(tt.displayPath)

			// Verify it's a valid 64-char hex string
			if len(storageID) != 64 {
				t.Errorf("expected 64-char hex string, got %d chars", len(storageID))
			}

			// Verify it's deterministic
			storageID2 := sharding.GenerateStorageID(tt.displayPath)
			if storageID != storageID2 {
				t.Error("GenerateStorageID is not deterministic")
			}

			// Verify it matches SHA-256
			hash := sha256.Sum256([]byte(tt.displayPath))
			expected := hex.EncodeToString(hash[:])
			if storageID != expected {
				t.Errorf("hash mismatch: expected %s, got %s", expected, storageID)
			}
		})
	}
}

// TestNormalizeRepoID verifies URL-to-path normalization.
func TestNormalizeRepoID(t *testing.T) {
	tests := []struct {
		name     string
		repoURL  string
		expected string
	}{
		{
			name:     "github https",
			repoURL:  "https://github.com/owner/repo",
			expected: "github.com/owner/repo",
		},
		{
			name:     "github with .git suffix",
			repoURL:  "https://github.com/owner/repo.git",
			expected: "github.com/owner/repo",
		},
		{
			name:     "gitlab",
			repoURL:  "https://gitlab.com/group/project",
			expected: "gitlab.com/group/project",
		},
		{
			name:     "git protocol",
			repoURL:  "git@github.com:owner/repo.git",
			expected: "git@github.com:owner/repo.git", // Invalid URL format, returns as-is
		},
		{
			name:     "custom domain",
			repoURL:  "https://git.company.com/team/service",
			expected: "git.company.com/team/service",
		},
		{
			name:     "with port",
			repoURL:  "https://github.com:443/owner/repo",
			expected: "github.com:443/owner/repo",
		},
		{
			name:     "go module with version",
			repoURL:  "github.com/google/uuid@v1.3.0",
			expected: "github.com/google/uuid@v1.3.0",
		},
		{
			name:     "go module with version - different domain",
			repoURL:  "golang.org/x/crypto@v0.17.0",
			expected: "golang.org/x/crypto@v0.17.0",
		},
		{
			name:     "go module without version",
			repoURL:  "github.com/gin-gonic/gin",
			expected: "github.com/gin-gonic/gin",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := normalizeRepoID(tt.repoURL)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

// TestStorageIDCollisionResistance ensures different inputs produce different IDs.
func TestStorageIDCollisionResistance(t *testing.T) {
	testCases := []string{
		"repo",
		"repo/",
		"repo/path",
		"repo-path",
		"repo_path",
		"github.com/a/b",
		"github.com/a/c",
		"gitlab.com/a/b",
	}

	seen := make(map[string]string)
	for _, input := range testCases {
		storageID := sharding.GenerateStorageID(input)
		if existing, found := seen[storageID]; found {
			t.Errorf("collision: %q and %q produce same storage ID", input, existing)
		}
		seen[storageID] = input
	}
}

func TestReservedManagedDisplayPathConflict(t *testing.T) {
	tests := []struct {
		name          string
		displayPath   string
		ingestionType pb.IngestionType
		wantErr       bool
	}{
		{
			name:          "guardian root reserved",
			displayPath:   "guardian",
			ingestionType: pb.IngestionType_INGESTION_GIT,
			wantErr:       true,
		},
		{
			name:          "guardian partition reserved",
			displayPath:   "guardian/dev-workspace",
			ingestionType: pb.IngestionType_INGESTION_GIT,
			wantErr:       true,
		},
		{
			name:          "guardian system reserved",
			displayPath:   "guardian-system",
			ingestionType: pb.IngestionType_INGESTION_GIT,
			wantErr:       true,
		},
		{
			name:          "doctor root reserved",
			displayPath:   "doctor",
			ingestionType: pb.IngestionType_INGESTION_GIT,
			wantErr:       true,
		},
		{
			name:          "doctor version reserved",
			displayPath:   "doctor/v1",
			ingestionType: pb.IngestionType_INGESTION_GIT,
			wantErr:       true,
		},
		{
			name:          "guardian ingestion allowed",
			displayPath:   "guardian/dev-workspace",
			ingestionType: pb.IngestionType_INGESTION_GUARDIAN,
			wantErr:       false,
		},
		{
			name:          "normal repo allowed",
			displayPath:   "github.com/radryc/guardian",
			ingestionType: pb.IngestionType_INGESTION_GIT,
			wantErr:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := reservedManagedDisplayPathConflict(tt.displayPath, tt.ingestionType)
			if tt.wantErr && err == nil {
				t.Fatalf("reservedManagedDisplayPathConflict(%q, %v) = nil, want error", tt.displayPath, tt.ingestionType)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("reservedManagedDisplayPathConflict(%q, %v) error = %v, want nil", tt.displayPath, tt.ingestionType, err)
			}
		})
	}
}

func TestGoModuleVersion(t *testing.T) {
	cases := []struct {
		in      string
		module  string
		version string
		ok      bool
	}{
		{"github.com/google/uuid@v1.3.0", "github.com/google/uuid", "v1.3.0", true},
		{"github.com/owner/repo.git@v2.0.0", "github.com/owner/repo", "v2.0.0", true},
		{"https://github.com/owner/repo", "", "", false},
		{"git@github.com:owner/repo.git", "", "", false},
		{"github.com/owner/repo", "", "", false},
	}
	for _, c := range cases {
		module, version, ok := goModuleVersion(c.in)
		if module != c.module || version != c.version || ok != c.ok {
			t.Errorf("goModuleVersion(%q) = (%q, %q, %v), want (%q, %q, %v)",
				c.in, module, version, ok, c.module, c.version, c.ok)
		}
	}
}

func TestValidateGitRef(t *testing.T) {
	valid := []string{"main", "feature/x-y.z", "v1.0.0", "0123456789012345678901234567890123456789", "refs/heads/main", "refs/tags/v1.0.0"}
	for _, r := range valid {
		if err := validateGitRef(r); err != nil {
			t.Errorf("validateGitRef(%q) = %v, want nil", r, err)
		}
	}
	invalid := []string{"", "  ", "foo bar", "a../b", "/leading", "trailing/", "a..b", "foo~1", "foo^1", "foo:bar"}
	for _, r := range invalid {
		if err := validateGitRef(r); err == nil {
			t.Errorf("validateGitRef(%q) = nil, want error", r)
		}
	}
}

func TestNormalizeLocalSource(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain path", in: "/srv/repos/myrepo", want: "/srv/repos/myrepo"},
		{name: "file url", in: "file:///srv/repos/myrepo", want: "/srv/repos/myrepo"},
		{name: "trim space", in: "  /srv/repo  ", want: "/srv/repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeLocalSource(tt.in); got != tt.want {
				t.Fatalf("normalizeLocalSource(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestLocalSourceDisplayPath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "absolute path", in: "/srv/repos/myrepo", want: "myrepo"},
		{name: "file url", in: "file:///srv/repos/myrepo", want: "myrepo"},
		{name: "trailing slash", in: "/srv/repos/myrepo/", want: "myrepo"},
		{name: "root", in: "/", want: "local-source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := localSourceDisplayPath(tt.in); got != tt.want {
				t.Fatalf("localSourceDisplayPath(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
