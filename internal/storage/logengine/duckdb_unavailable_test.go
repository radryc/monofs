//go:build !duckdb

package logengine

import (
	"errors"
	"testing"
)

func TestEngineEnableDuckDBWithoutBuildTagTierA(t *testing.T) {
	t.Parallel()

	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	if err := engine.EnableDuckDB(DuckDBConfig{}); !errors.Is(err, ErrDuckDBUnavailable) {
		t.Fatalf("EnableDuckDB = %v", err)
	}
}
