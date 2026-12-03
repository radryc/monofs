package logengine

import (
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/internal/storage/logquery"
)

func TestBuildLogDuckSQLTierA(t *testing.T) {
	t.Parallel()

	from := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	to := from.Add(2 * time.Hour)
	query := logquery.Query{
		Matchers: []logquery.Matcher{
			{Name: "service", Op: "=", Value: "svc"},
			{Name: "level", Op: "!=", Value: "debug"},
			{Name: "custom_label", Op: "=~", Value: "a.*"},
			{Name: "other_label", Op: "!~", Value: "b.*"},
		},
		LineFilters: []logquery.LineFilter{
			{Op: "|=", Value: "needle"},
			{Op: "!=", Value: "excluded"},
			{Op: "|~", Value: "re.*"},
			{Op: "!~", Value: "notme"},
			{Op: "??", Value: "ignored-op"},
		},
	}
	scope := QueryScope{Restricted: true, Partitions: []string{"p1", "p2"}}
	sql, args, err := buildLogDuckSQL([]string{"a.parquet", "b.parquet"}, query, "override", from, to, 25, scope)
	if err != nil {
		t.Fatalf("buildLogDuckSQL: %v", err)
	}
	for _, fragment := range []string{
		"SELECT timestamp, level, service, trace_id, span_id, raw_message, labels_json",
		"FROM read_parquet(['a.parquet', 'b.parquet']",
		"timestamp >= ?",
		"timestamp <= ?",
		"coalesce(service, '') = ?",
		"coalesce(level, '') <> ?",
		"regexp_matches(",
		"NOT regexp_matches(",
		"contains(raw_message, ?)",
		"NOT contains(raw_message, ?)",
		"ORDER BY timestamp DESC",
		"LIMIT ?",
	} {
		if !strings.Contains(sql, fragment) {
			t.Fatalf("sql missing %q:\n%s", fragment, sql)
		}
	}
	// partitionExpr (2), from, to, four matchers, four recognised line filters,
	// two scope partitions and the limit.
	if len(args) != 2+2+8+1+4+4+1 {
		t.Fatalf("args = %d (%v)", len(args), args)
	}
	if args[len(args)-1] != 25 {
		t.Fatalf("limit arg = %v", args[len(args)-1])
	}

	// Unrestricted scope with no time bounds and no limit must not append a
	// WHERE clause or a limit.
	sql, args, err = buildLogDuckSQL(nil, logquery.Query{}, "", time.Time{}, time.Time{}, 0, QueryScope{})
	if err != nil {
		t.Fatalf("minimal build: %v", err)
	}
	if strings.Contains(sql, "WHERE") || strings.Contains(sql, "LIMIT") {
		t.Fatalf("unexpected predicates: %s", sql)
	}
	if len(args) != 2 {
		t.Fatalf("minimal args = %v", args)
	}

	// Restricted scope with no partitions fails closed with FALSE.
	sql, _, err = buildLogDuckSQL(nil, logquery.Query{}, "", time.Time{}, time.Time{}, 0, QueryScope{Restricted: true})
	if err != nil {
		t.Fatalf("restricted build: %v", err)
	}
	if !strings.Contains(sql, "FALSE") {
		t.Fatalf("restricted empty scope must fail closed: %s", sql)
	}
}

func TestBuildMetricDuckSQLTierA(t *testing.T) {
	t.Parallel()

	from := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	to := from.Add(time.Hour)
	query := MetricQuery{
		MetricName: "cpu_usage",
		Service:    "node",
		LabelMatchers: []MetricLabelMatcher{
			{Name: "env", Type: MetricMatchEqual, Value: "prod"},
			{Name: "region", Type: MetricMatchNotEqual, Value: "eu"},
			{Name: "pod", Type: MetricMatchRegexp, Value: "api-.*"},
			{Name: "node", Type: MetricMatchNotRegexp, Value: "db-.*"},
		},
	}
	sql, args, err := buildMetricDuckSQL([]string{"m.parquet"}, query, from, to)
	if err != nil {
		t.Fatalf("buildMetricDuckSQL: %v", err)
	}
	for _, fragment := range []string{"FROM read_parquet(['m.parquet']", "metric_name = ?", "service = ?", "timestamp >= ?", "timestamp <= ?"} {
		if !strings.Contains(sql, fragment) {
			t.Fatalf("sql missing %q:\n%s", fragment, sql)
		}
	}
	if len(args) != 2+2+2+8 {
		t.Fatalf("args = %d (%v)", len(args), args)
	}

	if _, _, err := buildMetricDuckSQL(nil, MetricQuery{
		LabelMatchers: []MetricLabelMatcher{{Name: "bad", Type: MetricMatchType("bogus")}},
	}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected unsupported matcher error")
	}

	sql, _, err = buildMetricDuckSQL(nil, MetricQuery{}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("minimal metric build: %v", err)
	}
	if strings.Contains(sql, "WHERE") {
		t.Fatalf("unexpected where: %s", sql)
	}
}

func TestBuildTraceDuckSQLTierA(t *testing.T) {
	t.Parallel()

	from := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	to := from.Add(30 * time.Minute)
	scope := QueryScope{Restricted: true, Partitions: []string{"p1"}}
	sql, args, err := buildTraceDuckSQL([]string{"t.parquet"}, "trace-1", "svc", from, to, 10, scope)
	if err != nil {
		t.Fatalf("buildTraceDuckSQL: %v", err)
	}
	for _, fragment := range []string{"FROM read_parquet(['t.parquet']", "trace_id = ?", "service = ?", "timestamp >= ?", "timestamp <= ?", "ORDER BY timestamp DESC", "LIMIT ?"} {
		if !strings.Contains(sql, fragment) {
			t.Fatalf("sql missing %q:\n%s", fragment, sql)
		}
	}
	if len(args) != 2+2+2+2+1+1 {
		t.Fatalf("args = %d (%v)", len(args), args)
	}

	sql, _, err = buildTraceDuckSQL(nil, "", "", time.Time{}, time.Time{}, 0, QueryScope{})
	if err != nil {
		t.Fatalf("minimal trace build: %v", err)
	}
	if strings.Contains(sql, "WHERE") || strings.Contains(sql, "LIMIT") {
		t.Fatalf("unexpected predicates: %s", sql)
	}
}

func TestBuildSQLDatasetTierA(t *testing.T) {
	t.Parallel()

	from := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	to := from.Add(time.Hour)
	scope := QueryScope{Restricted: true, Partitions: []string{"p1"}}

	for _, dataset := range []string{"logs", "metrics", "traces"} {
		sql, args := buildSQLDataset([]string{"x.parquet"}, dataset, from, to, scope)
		if !strings.Contains(sql, "FROM read_parquet(['x.parquet']") {
			t.Fatalf("%s: missing parquet source: %s", dataset, sql)
		}
		if !strings.Contains(sql, "timestamp >= ?") || !strings.Contains(sql, "timestamp <= ?") {
			t.Fatalf("%s: missing time range: %s", dataset, sql)
		}
		if !strings.Contains(sql, "IN (?)") {
			t.Fatalf("%s: missing scope filter: %s", dataset, sql)
		}
		if len(args) < 5 {
			t.Fatalf("%s: args = %v", dataset, args)
		}
		// Empty file set returns the typed empty relation without args.
		empty, emptyArgs := buildSQLDataset(nil, dataset, from, to, scope)
		if !strings.Contains(empty, "WHERE FALSE") || emptyArgs != nil {
			t.Fatalf("%s: empty dataset = %q args=%v", dataset, empty, emptyArgs)
		}
	}

	// Unknown dataset falls back to the generic empty relation, with and
	// without files.
	if sql, args := buildSQLDataset([]string{"x.parquet"}, "unknown", from, to, QueryScope{}); !strings.Contains(sql, "WHERE FALSE") || args != nil {
		t.Fatalf("unknown dataset = %q args=%v", sql, args)
	}
	if sql := emptySQLDataset("unknown"); !strings.Contains(sql, "CAST(NULL AS BIGINT) AS timestamp") {
		t.Fatalf("unknown empty dataset = %q", sql)
	}

	// Unrestricted, unbounded requests skip the WHERE clause.
	for _, dataset := range []string{"logs", "metrics", "traces"} {
		sql, _ := buildSQLDataset([]string{"x.parquet"}, dataset, time.Time{}, time.Time{}, QueryScope{})
		if strings.Contains(sql, "WHERE") {
			t.Fatalf("%s: unexpected where: %s", dataset, sql)
		}
	}
}

func TestWithServiceMatcherAndScope(t *testing.T) {
	t.Parallel()

	query := withServiceMatcher(logquery.Query{}, "   ")
	if len(query.Matchers) != 0 {
		t.Fatalf("blank service added matcher: %+v", query)
	}
	query = withServiceMatcher(logquery.Query{}, "svc")
	if len(query.Matchers) != 1 || query.Matchers[0].Name != "service" || query.Matchers[0].Value != "svc" {
		t.Fatalf("service matcher = %+v", query.Matchers)
	}

	var where []string
	var args []any
	appendScope(&where, &args, duckSQLExpr{sql: "partition", args: []any{"a"}}, QueryScope{})
	if len(where) != 0 || len(args) != 0 {
		t.Fatalf("unrestricted scope mutated: %v %v", where, args)
	}
	appendScope(&where, &args, duckSQLExpr{sql: "partition", args: []any{"a"}}, QueryScope{Restricted: true, Partitions: []string{"p1", "p2"}})
	if len(where) != 1 || len(args) != 3 {
		t.Fatalf("scope where=%v args=%v", where, args)
	}
}
