package backup

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// VacuumInto writes a consistent SQLite snapshot with VACUUM INTO. It shells
// out to the sqlite3 CLI (present in the backup image) so the backup binary
// does not link a SQLite driver. It works while the database is open by the
// owning service, which is what Kestrel and the Agent session store need.
func VacuumInto(ctx context.Context, dbPath, outPath string) error {
	if strings.TrimSpace(dbPath) == "" || strings.TrimSpace(outPath) == "" {
		return fmt.Errorf("backup: sqlite database and output paths are required")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return err
	}
	// VACUUM INTO refuses to overwrite; remove the previous snapshot first.
	_ = os.Remove(outPath)
	escaped := strings.ReplaceAll(outPath, "'", "''")
	cmd := exec.CommandContext(ctx, "sqlite3", dbPath, fmt.Sprintf("VACUUM INTO '%s';", escaped))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("backup: vacuum %s: %w: %s", dbPath, err, strings.TrimSpace(string(out)))
	}
	if info, err := os.Stat(outPath); err != nil || info.Size() == 0 {
		return fmt.Errorf("backup: vacuum %s produced no snapshot", dbPath)
	}
	return nil
}
