package logengine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTierATestFile(t *testing.T, dir, relative, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", relative, err)
	}
}

// --- minimal database/sql driver used to exercise the DuckDB SQL console ---

type fakeSQLDB struct {
	astJSON  string
	astErr   error
	columns  []string
	types    []string
	rows     [][]driver.Value
	queryErr error
	nextErr  error
}

type fakeSQLConnector struct{ db *fakeSQLDB }

func (c *fakeSQLConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeSQLConn{db: c.db}, nil
}
func (c *fakeSQLConnector) Driver() driver.Driver { return fakeSQLDriver{} }

type fakeSQLDriver struct{}

func (fakeSQLDriver) Open(string) (driver.Conn, error) { return nil, errors.New("not implemented") }

type fakeSQLConn struct{ db *fakeSQLDB }

func (c *fakeSQLConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *fakeSQLConn) Close() error                        { return nil }
func (c *fakeSQLConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

func (c *fakeSQLConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.db.queryErr != nil {
		return nil, c.db.queryErr
	}
	if strings.Contains(query, "json_serialize_sql") {
		if c.db.astErr != nil {
			return nil, c.db.astErr
		}
		return &fakeSQLRows{
			columns: []string{"ast"},
			types:   []string{"VARCHAR"},
			rows:    [][]driver.Value{{c.db.astJSON}},
		}, nil
	}
	return &fakeSQLRows{columns: c.db.columns, types: c.db.types, rows: c.db.rows, nextErr: c.db.nextErr}, nil
}

type fakeSQLRows struct {
	columns []string
	types   []string
	rows    [][]driver.Value
	index   int
	nextErr error
}

func (r *fakeSQLRows) Columns() []string { return r.columns }
func (r *fakeSQLRows) Close() error      { return nil }
func (r *fakeSQLRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		if r.nextErr != nil {
			err := r.nextErr
			r.nextErr = nil
			return err
		}
		return io.EOF
	}
	row := r.rows[r.index]
	r.index++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i]
		} else {
			dest[i] = nil
		}
	}
	return nil
}
func (r *fakeSQLRows) ColumnTypeDatabaseTypeName(index int) string {
	if index < len(r.types) {
		return r.types[index]
	}
	return ""
}

type fakeDuckBackend struct {
	db       *sql.DB
	pingErr  error
	stats    DuckDBStats
	closed   bool
	streamed bool
}

func newFakeDuckBackend(cfg *fakeSQLDB) *fakeDuckBackend {
	return &fakeDuckBackend{db: sql.OpenDB(&fakeSQLConnector{db: cfg})}
}

func (f *fakeDuckBackend) QueryDuckDB(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return f.db.QueryContext(ctx, query, args...)
}
func (f *fakeDuckBackend) Ping(context.Context) error { return f.pingErr }
func (f *fakeDuckBackend) Stats() DuckDBStats         { return f.stats }
func (f *fakeDuckBackend) Close() error {
	f.closed = true
	return f.db.Close()
}
func (f *fakeDuckBackend) StreamLogs(context.Context, string, string, time.Time, time.Time, int, func(LogRecord) error) error {
	return nil
}
func (f *fakeDuckBackend) StreamMetrics(context.Context, MetricQuery, time.Time, time.Time, func(MetricRecord) error) error {
	return nil
}
func (f *fakeDuckBackend) StreamTraces(context.Context, string, string, time.Time, time.Time, int, func(SpanRecord) error) error {
	return nil
}

func minimalAST() string {
	return `{"error":false,"statements":[{"node":{"type":"SELECT_NODE"}}]}`
}

func newSQLTestEngine(t *testing.T, cfg *fakeSQLDB) *LogEngine {
	t.Helper()
	if cfg.astJSON == "" {
		cfg.astJSON = minimalAST()
	}
	engine := New(NewMockS3Store(t.TempDir()), Config{LocalCacheDir: t.TempDir()})
	engine.duck = newFakeDuckBackend(cfg)
	return engine
}

func TestQueryDuckDBSQLUnavailable(t *testing.T) {
	t.Parallel()

	if _, err := (&LogEngine{}).QueryDuckDBSQL(context.Background(), "logs", "select 1", time.Time{}, time.Time{}, 0, QueryScope{}); !errors.Is(err, ErrDuckDBUnavailable) {
		t.Fatalf("nil engine error = %v", err)
	}
	if _, err := (&LogEngine{}).QueryPartial(context.Background(), "logs", "select 1", time.Time{}, time.Time{}, 0, QueryScope{}); !errors.Is(err, ErrDuckDBUnavailable) {
		t.Fatalf("nil engine partial error = %v", err)
	}
}

func TestQueryDuckDBSQLValidationAndRanges(t *testing.T) {
	t.Parallel()

	engine := newSQLTestEngine(t, &fakeSQLDB{})
	ctx := context.Background()
	now := time.Now().UTC()

	cases := []struct {
		name    string
		dataset string
		query   string
		from    time.Time
		to      time.Time
	}{
		{"bad dataset", "bogus", "select 1", now.Add(-time.Minute), now},
		{"empty query", "logs", "  ", now.Add(-time.Minute), now},
		{"not select", "logs", "delete from logs", now.Add(-time.Minute), now},
		{"placeholder", "logs", "select * from logs where x = ?", now.Add(-time.Minute), now},
		{"multiple statements", "logs", "select 1; select 2", now.Add(-time.Minute), now},
		{"empty range", "logs", "select 1", now, now},
		{"range too large", "logs", "select 1", now.Add(-8 * 24 * time.Hour), now},
	}
	for _, tc := range cases {
		if _, err := engine.QueryDuckDBSQL(ctx, tc.dataset, tc.query, tc.from, tc.to, 0, QueryScope{}); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}

	// Zero bounds are defaulted, not rejected.
	cfg := &fakeSQLDB{columns: []string{"n"}, types: []string{"BIGINT"}, rows: [][]driver.Value{{int64(1)}}}
	engine = newSQLTestEngine(t, cfg)
	result, err := engine.QueryDuckDBSQL(ctx, " LOGS ", "select 1 as n;", time.Time{}, time.Time{}, 0, QueryScope{})
	if err != nil {
		t.Fatalf("default bounds: %v", err)
	}
	if result.Dataset != "logs" || result.RowCount != 1 {
		t.Fatalf("result = %+v", result)
	}
}

func TestQueryDuckDBSQLASTValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Now().UTC()
	from, to := now.Add(-time.Minute), now

	asts := map[string]string{
		"parse error":          `{"error":true,"error_message":"boom"}`,
		"parse error empty":    `{"error":true}`,
		"no statements":        `{"error":false,"statements":[]}`,
		"table function":       `{"error":false,"statements":[{"node":{"type":"TABLE_FUNCTION","function":{"function_name":"read_csv"}}}]}`,
		"unnamed table fn":     `{"error":false,"statements":[{"node":{"type":"TABLE_FUNCTION"}}]}`,
		"schema table":         `{"error":false,"statements":[{"node":{"type":"BASE_TABLE","schema_name":"main","table_name":"logs"}}]}`,
		"unnamed table":        `{"error":false,"statements":[{"node":{"type":"BASE_TABLE"}}]}`,
		"other table":          `{"error":false,"statements":[{"node":{"type":"BASE_TABLE","table_name":"secret"}}]}`,
		"dangerous function":   `{"error":false,"statements":[{"node":{"type":"SELECT_NODE","function_name":"read_parquet"}}]}`,
		"dataset CTE redefine": `{"error":false,"statements":[{"node":{"type":"SELECT_NODE","cte_map":{"map":[{"key":"logs"}]}}}]}`,
	}
	for name, ast := range asts {
		engine := newSQLTestEngine(t, &fakeSQLDB{astJSON: ast})
		if _, err := engine.QueryDuckDBSQL(ctx, "logs", "select 1", from, to, 0, QueryScope{}); err == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}

	// A query that redefines the dataset is rejected by the pre-filter before
	// the AST is even parsed.
	engine := newSQLTestEngine(t, &fakeSQLDB{})
	if _, err := engine.QueryDuckDBSQL(ctx, "logs", "with logs as (select 1) select * from logs", from, to, 0, QueryScope{}); err == nil {
		t.Fatal("expected dataset redefinition rejection")
	}

	// A CTE alias that is not the dataset is allowed.
	engine = newSQLTestEngine(t, &fakeSQLDB{
		astJSON: `{"error":false,"statements":[{"node":{"type":"SELECT_NODE","cte_map":{"map":[{"key":"other"}]},"children":[{"type":"BASE_TABLE","table_name":"other"}]}}]}`,
		columns: []string{"n"},
		rows:    [][]driver.Value{{int64(1)}},
	})
	if _, err := engine.QueryDuckDBSQL(ctx, "logs", "with other as (select 1) select * from other", from, to, 0, QueryScope{}); err != nil {
		t.Fatalf("CTE alias rejected: %v", err)
	}
}

func TestQueryDuckDBSQLASTVariants(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Now().UTC()
	from, to := now.Add(-time.Minute), now

	// Invalid JSON string AST.
	engine := newSQLTestEngine(t, &fakeSQLDB{astJSON: "not-json"})
	if _, err := engine.QueryDuckDBSQL(ctx, "logs", "select 1", from, to, 0, QueryScope{}); err == nil {
		t.Fatal("expected invalid AST error")
	}

	// Non-string/non-map AST type.
	engine = newSQLTestEngine(t, &fakeSQLDB{astJSON: ""})
	engine.duck.(*fakeDuckBackend).db = sql.OpenDB(&fakeSQLConnector{db: &fakeSQLDB{astJSON: "1"}})
	if _, err := engine.QueryDuckDBSQL(ctx, "logs", "select 1", from, to, 0, QueryScope{}); err == nil {
		t.Fatal("expected unexpected AST type error")
	}

	// AST query failure.
	engine = newSQLTestEngine(t, &fakeSQLDB{astErr: errors.New("ast down")})
	if _, err := engine.QueryDuckDBSQL(ctx, "logs", "select 1", from, to, 0, QueryScope{}); err == nil {
		t.Fatal("expected AST query error")
	}
}

func TestQueryDuckDBSQLRowsAndTruncation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Now().UTC()
	from, to := now.Add(-time.Minute), now

	cfg := &fakeSQLDB{
		columns: []string{"n", "msg", "when", "raw"},
		types:   []string{"BIGINT", "VARCHAR", "TIMESTAMP", "BLOB"},
		rows: [][]driver.Value{
			{int64(1), "hello", now, []byte("blob")},
			{int64(2), strings.Repeat("x", maxDuckDBSQLValueSize+10), now, sql.RawBytes("raw")},
		},
	}
	engine := newSQLTestEngine(t, cfg)
	result, err := engine.QueryDuckDBSQL(ctx, "logs", "select * from logs", from, to, 10, QueryScope{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if result.RowCount != 2 || len(result.Rows) != 2 {
		t.Fatalf("rows = %d rowcount=%d", len(result.Rows), result.RowCount)
	}
	if len(result.Types) != 4 || result.Types[0] != "BIGINT" {
		t.Fatalf("types = %v", result.Types)
	}
	if got := result.Rows[1][1].(string); !strings.HasSuffix(got, "… [truncated]") {
		t.Fatalf("long value not truncated: %q", got)
	}
	if got := result.Rows[0][2].(string); got != now.Format(time.RFC3339Nano) {
		t.Fatalf("timestamp = %q", got)
	}

	// Truncate when the returned row count exceeds the requested limit.
	cfg = &fakeSQLDB{columns: []string{"n"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}, {int64(3)}}}
	engine = newSQLTestEngine(t, cfg)
	result, err = engine.QueryDuckDBSQL(ctx, "logs", "select * from logs", from, to, 2, QueryScope{})
	if err != nil {
		t.Fatalf("limit query: %v", err)
	}
	if !result.Truncated || result.RowCount != 2 || len(result.Rows) != 2 {
		t.Fatalf("truncation result = %+v", result)
	}

	// QueryPartial rejects truncation instead of silently cutting data.
	if _, err := engine.QueryPartial(ctx, "logs", "select * from logs", from, to, 2, QueryScope{}); err == nil {
		t.Fatal("expected partial truncation error")
	}

	// Byte budget truncation honours errorOnTruncate.
	engine = newSQLTestEngine(t, &fakeSQLDB{columns: []string{"v"}, rows: [][]driver.Value{{strings.Repeat("y", 64)}}})
	result, err = engine.queryDuckDBSQL(ctx, "logs", "select * from logs", from, to, 10, QueryScope{}, 10, 8, false)
	if err != nil {
		t.Fatalf("byte truncation: %v", err)
	}
	if !result.Truncated || result.RowCount != 0 {
		t.Fatalf("byte truncation result = %+v", result)
	}
	if _, err := engine.queryDuckDBSQL(ctx, "logs", "select * from logs", from, to, 10, QueryScope{}, 10, 8, true); err == nil {
		t.Fatal("expected byte-truncation error")
	}
}

func TestQueryDuckDBSQLErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Now().UTC()
	from, to := now.Add(-time.Minute), now

	// Query execution error.
	engine := newSQLTestEngine(t, &fakeSQLDB{queryErr: errors.New("query down")})
	if _, err := engine.QueryDuckDBSQL(ctx, "logs", "select 1", from, to, 0, QueryScope{}); err == nil {
		t.Fatal("expected query error")
	}

	// Row iteration error.
	engine = newSQLTestEngine(t, &fakeSQLDB{columns: []string{"n"}, rows: [][]driver.Value{{int64(1)}}, nextErr: errors.New("next down")})
	if _, err := engine.QueryDuckDBSQL(ctx, "logs", "select 1", from, to, 0, QueryScope{}); err == nil {
		t.Fatal("expected row iteration error")
	}
}

func TestPlanDuckDBSQLFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})

	// Unknown dataset.
	if _, err := engine.planDuckDBSQLFiles(ctx, "bogus", time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected unsupported dataset error")
	}

	// A chunk directory without data maps to ErrGhostChunk and is skipped.
	writeTierATestFile(t, dir, "chunks/logs/chunk-1/metadata.json", "{}")
	paths, err := engine.planDuckDBSQLFiles(ctx, "logs", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("ghost chunk should be skipped, got %v", paths)
	}

	// Listing errors are wrapped.
	engine.store = NewCachedStore(errorStore{listErr: errors.New("list down")}, t.TempDir())
	if _, err := engine.planDuckDBSQLFiles(ctx, "metrics", time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected listing error")
	}
}

type errorStore struct {
	listErr error
	readErr error
}

func (s errorStore) Write(context.Context, string, io.Reader) error { return nil }
func (s errorStore) Read(context.Context, string) (io.ReadSeekCloser, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return nil, ErrGhostChunk
}
func (s errorStore) ListChunks(context.Context, string) ([]string, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return nil, nil
}
func (s errorStore) Delete(context.Context, string) error { return nil }

func TestQueryDuckDBSQLScanError(t *testing.T) {
	t.Parallel()

	// A row with fewer values than columns still scans (missing values are
	// NULL); this also exercises the value normalisation default branch.
	cfg := &fakeSQLDB{columns: []string{"n"}, rows: [][]driver.Value{{}}}
	engine := newSQLTestEngine(t, cfg)
	now := time.Now().UTC()
	result, err := engine.QueryDuckDBSQL(context.Background(), "logs", "select * from logs", now.Add(-time.Minute), now, 0, QueryScope{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(result.Rows) != 1 || result.Rows[0][0] != nil {
		t.Fatalf("rows = %v", result.Rows)
	}
	_ = fmt.Sprint(result)
}
