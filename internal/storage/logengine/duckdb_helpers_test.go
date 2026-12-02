package logengine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSQLQuoteAndSources(t *testing.T) {
	t.Parallel()

	if got := sqlQuote("o'brien"); got != "'o''brien'" {
		t.Fatalf("sqlQuote = %q", got)
	}
	got := duckParquetSource([]string{"a.parquet", "b'c.parquet"})
	if !strings.Contains(got, "union_by_name = true") || !strings.Contains(got, "'b''c.parquet'") {
		t.Fatalf("duckParquetSource = %q", got)
	}
	got = duckMetricParquetSource([]string{"a.parquet"})
	if strings.Contains(got, "union_by_name") || !strings.Contains(got, "hive_partitioning = true") {
		t.Fatalf("duckMetricParquetSource = %q", got)
	}
}

func TestJSONPathExpressions(t *testing.T) {
	t.Parallel()

	if got := jsonPathKey(`a"b`); got != `"a\"b"` {
		t.Fatalf("jsonPathKey = %q", got)
	}

	expr := jsonPathExpr("labels_json", "service")
	if len(expr.args) != 1 || expr.args[0] != `$."service"` {
		t.Fatalf("service expr = %+v", expr)
	}
	expr = jsonPathExpr("labels_json", "guardian.partition")
	if len(expr.args) != 2 {
		t.Fatalf("dotted expr args = %v", expr.args)
	}
	if !strings.Contains(expr.sql, "coalesce(") {
		t.Fatalf("dotted expr sql = %q", expr.sql)
	}

	part := partitionExpr("labels_json")
	if len(part.args) != 2 || !strings.Contains(part.sql, "partition_name") {
		t.Fatalf("partitionExpr = %+v", part)
	}
}

func TestAppendPredicate(t *testing.T) {
	t.Parallel()

	expr := duckSQLExpr{sql: "col", args: []any{"a"}}
	for _, op := range []string{"=", "!=", "=~", "!~"} {
		var where []string
		var args []any
		appendPredicate(&where, &args, expr, op, "value")
		if len(where) != 1 || len(args) != 2 {
			t.Fatalf("%s: where=%v args=%v", op, where, args)
		}
	}
	var where []string
	var args []any
	appendPredicate(&where, &args, expr, "??", "value")
	if len(where) != 0 || len(args) != 0 {
		t.Fatalf("unknown op mutated: %v %v", where, args)
	}
}

func TestLogMatcherExpr(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"service", "service_name", "level", "severity_text", "trace_id", "span_id", "body", "raw_message"} {
		expr := logMatcherExpr(name)
		if expr.sql == "" {
			t.Fatalf("logMatcherExpr(%q) is empty", name)
		}
	}
	expr := logMatcherExpr("custom_label")
	if !strings.Contains(expr.sql, "json_extract_string") {
		t.Fatalf("custom matcher = %+v", expr)
	}
}

func TestDangerousDuckDBFunctions(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"read_parquet", " READ_FILE ", "httpfs", "load_extension", "postgres_scan"} {
		if !isDangerousDuckDBFunction(name) {
			t.Fatalf("isDangerousDuckDBFunction(%q) = false", name)
		}
	}
	for _, name := range []string{"count", "sum", "json_extract_string", ""} {
		if isDangerousDuckDBFunction(name) {
			t.Fatalf("isDangerousDuckDBFunction(%q) = true", name)
		}
	}
}

type stringerValue struct{}

func (stringerValue) String() string { return "stringer" }

func TestNormalizeDuckDBSQLValue(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		in   any
		want any
	}{
		{nil, nil},
		{[]byte("bytes"), "bytes"},
		{"string", "string"},
		{ts, ts.Format(time.RFC3339Nano)},
		{sql.RawBytes("raw"), "raw"},
		{stringerValue{}, "stringer"},
		{42, 42},
	}
	for _, tt := range tests {
		if got := normalizeDuckDBSQLValue(tt.in); fmt.Sprint(got) != fmt.Sprint(tt.want) {
			t.Fatalf("normalizeDuckDBSQLValue(%T) = %v, want %v", tt.in, got, tt.want)
		}
	}

	long := strings.Repeat("x", maxDuckDBSQLValueSize+5)
	got := truncateDuckDBSQLString(long)
	if !strings.HasSuffix(got, "… [truncated]") || len(got) <= maxDuckDBSQLValueSize {
		t.Fatalf("truncate length = %d", len(got))
	}
	if short := truncateDuckDBSQLString("short"); short != "short" {
		t.Fatalf("short truncate = %q", short)
	}
}
