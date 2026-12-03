package logengine

import (
	"context"
	"testing"
	"time"
)

func TestNormalizeAggregateSpecsTierA(t *testing.T) {
	t.Parallel()

	if _, err := NormalizeAggregateSpecs([]AggregateSpec{{Op: AggregateOp("bogus")}}); err == nil {
		t.Fatal("expected unsupported op error")
	}
	if _, err := NormalizeAggregateSpecs([]AggregateSpec{{Op: AggregateSum}}); err == nil {
		t.Fatal("expected missing field error")
	}
	specs, err := NormalizeAggregateSpecs([]AggregateSpec{
		{Op: AggregateCount},
		{Op: AggregateSum, Field: " value "},
		{Op: AggregateMax, Field: "value", Alias: "custom"},
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if specs[0].Alias != "count" || specs[1].Alias != "sum_value" || specs[1].Field != "value" || specs[2].Alias != "custom" {
		t.Fatalf("specs = %+v", specs)
	}
	if _, err := NormalizeAggregateSpecs([]AggregateSpec{
		{Op: AggregateCount, Alias: "count"},
		{Op: AggregateCount, Alias: "count"},
	}); err == nil {
		t.Fatal("expected duplicate alias error")
	}
	specs, err = NormalizeAggregateSpecs(nil)
	if err != nil || len(specs) != 1 || specs[0].Alias != "count" {
		t.Fatalf("empty specs = %+v, %v", specs, err)
	}
}

func TestAggregateGroupHelpersTierA(t *testing.T) {
	t.Parallel()

	logRecord := LogRecord{
		Service:    "svc",
		Level:      "warn",
		TraceID:    "trace",
		SpanID:     "span",
		RawMessage: "body",
		Labels:     map[string]string{"guardian.partition": "p1", "env": "prod", "guardian_partition": "p1b"},
	}
	fields := []string{"partition", "service", "service_name", "level", "severity_text", "trace_id", "span_id", "body", "raw_message", "labels.env", "attributes.region", "env"}
	group := aggregateLogGroup(logRecord, fields)
	if group["partition"] != "p1" || group["service"] != "svc" || group["service_name"] != "svc" ||
		group["level"] != "warn" || group["severity_text"] != "warn" || group["trace_id"] != "trace" ||
		group["span_id"] != "span" || group["body"] != "body" || group["raw_message"] != "body" ||
		group["labels.env"] != "prod" || group["attributes.region"] != "" || group["env"] != "prod" {
		t.Fatalf("log group = %+v", group)
	}

	metric := MetricRecord{Service: "svc", MetricName: "cpu", Labels: map[string]string{"guardian.partition": "p2", "host": "h1"}}
	group = aggregateMetricGroup(metric, []string{"partition", "service", "metric_name", "labels.host", "host"})
	if group["partition"] != "p2" || group["service"] != "svc" || group["metric_name"] != "cpu" ||
		group["labels.host"] != "h1" || group["host"] != "h1" {
		t.Fatalf("metric group = %+v", group)
	}

	span := SpanRecord{
		Service:    "svc",
		TraceID:    "t1",
		SpanID:     "s1",
		Name:       "op",
		StatusCode: "OK",
		Attributes: map[string]string{"guardian.partition": "p3", "http.method": "GET"},
	}
	group = aggregateSpanGroup(span, []string{"partition", "service", "trace_id", "span_id", "name", "status_code", "attributes.http.method", "http.method"})
	if group["partition"] != "p3" || group["service"] != "svc" || group["trace_id"] != "t1" ||
		group["span_id"] != "s1" || group["name"] != "op" || group["status_code"] != "OK" ||
		group["attributes.http.method"] != "GET" || group["http.method"] != "GET" {
		t.Fatalf("span group = %+v", group)
	}

	if got := aggregateGroupKey(map[string]string{"a": "1", "b": "2"}, []string{"a", "b"}); got == "" {
		t.Fatal("empty group key")
	}
}

func TestAggregateFieldHelpersTierA(t *testing.T) {
	t.Parallel()

	logFields := map[string]bool{
		"partition": true, "service": true, "service_name": true, "level": true,
		"severity_text": true, "trace_id": true, "span_id": true, "body": true,
		"raw_message": true, "labels.env": true, "attributes.x": true,
	}
	for field, want := range logFields {
		if _, ok := aggregateGroupField(SignalLogs, field); ok != want {
			t.Fatalf("logs group field %q = %v", field, ok)
		}
	}
	if _, ok := aggregateGroupField(SignalLogs, "metric_name"); ok {
		t.Fatal("logs accepted metric field")
	}
	if _, ok := aggregateGroupField(SignalLogs, "  "); ok {
		t.Fatal("blank field accepted")
	}
	for _, field := range []string{"partition", "service", "metric_name", "labels.env"} {
		if _, ok := aggregateGroupField(SignalMetrics, field); !ok {
			t.Fatalf("metrics rejected %q", field)
		}
	}
	if _, ok := aggregateGroupField(SignalMetrics, "level"); ok {
		t.Fatal("metrics accepted level")
	}
	for _, field := range []string{"partition", "service", "trace_id", "span_id", "name", "status_code", "attributes.x"} {
		if _, ok := aggregateGroupField(SignalTraces, field); !ok {
			t.Fatalf("traces rejected %q", field)
		}
	}
	if _, ok := aggregateGroupField(SignalTraces, "level"); ok {
		t.Fatal("traces accepted level")
	}
	if _, ok := aggregateGroupField(Signal("bogus"), "service"); ok {
		t.Fatal("unknown signal accepted field")
	}

	if !aggregateNumericField(SignalLogs, "timestamp") || aggregateNumericField(SignalLogs, "value") {
		t.Fatal("log numeric field mismatch")
	}
	if !aggregateNumericField(SignalMetrics, "timestamp") || !aggregateNumericField(SignalMetrics, "value") || aggregateNumericField(SignalMetrics, "end_time") {
		t.Fatal("metric numeric field mismatch")
	}
	if !aggregateNumericField(SignalTraces, "timestamp") || !aggregateNumericField(SignalTraces, "end_time") || aggregateNumericField(SignalTraces, "value") {
		t.Fatal("trace numeric field mismatch")
	}
	if aggregateNumericField(Signal("bogus"), "timestamp") {
		t.Fatal("unknown signal numeric field")
	}

	ts := time.Unix(10, 20).UTC()
	if v, ok := aggregateNumericValue(SignalLogs, "timestamp", LogRecord{Timestamp: ts}); !ok || v != ts.UnixNano() {
		t.Fatalf("log timestamp value = %v %v", v, ok)
	}
	if _, ok := aggregateNumericValue(SignalLogs, "value", LogRecord{}); ok {
		t.Fatal("log value should not be numeric")
	}
	if v, ok := aggregateNumericValue(SignalMetrics, "timestamp", MetricRecord{Timestamp: ts}); !ok || v != ts.UnixNano() {
		t.Fatalf("metric timestamp = %v", v)
	}
	if v, ok := aggregateNumericValue(SignalMetrics, "value", MetricRecord{Value: 2.5}); !ok || v != 2.5 {
		t.Fatalf("metric value = %v", v)
	}
	if _, ok := aggregateNumericValue(SignalMetrics, "end_time", MetricRecord{}); ok {
		t.Fatal("metric end_time should not be numeric")
	}
	if v, ok := aggregateNumericValue(SignalTraces, "timestamp", SpanRecord{Timestamp: ts}); !ok || v != ts.UnixNano() {
		t.Fatalf("trace timestamp = %v", v)
	}
	if v, ok := aggregateNumericValue(SignalTraces, "end_time", SpanRecord{EndTime: ts}); !ok || v != ts.UnixNano() {
		t.Fatalf("trace end time = %v", v)
	}
	if _, ok := aggregateNumericValue(SignalTraces, "value", SpanRecord{}); ok {
		t.Fatal("trace value should not be numeric")
	}
	if _, ok := aggregateNumericValue(Signal("bogus"), "timestamp", nil); ok {
		t.Fatal("unknown signal numeric value")
	}
}

func TestAggregateNumberHelpersTierA(t *testing.T) {
	t.Parallel()

	cases := []struct {
		left, right, want any
	}{
		{nil, int64(3), int64(3)},
		{int64(2), int64(3), int64(5)},
		{int64(2), float64(1.5), 3.5},
		{float64(2.5), int64(1), 3.5},
		{float64(1.5), float64(2.5), 4.0},
		{"unsupported", int64(1), "unsupported"},
	}
	for _, tc := range cases {
		if got := addNumbers(tc.left, tc.right); got != tc.want {
			t.Fatalf("addNumbers(%v, %v) = %v, want %v", tc.left, tc.right, got, tc.want)
		}
	}

	compareCases := []struct {
		left, right any
		want        int
	}{
		{int64(1), int64(2), -1},
		{int64(2), int64(1), 1},
		{int64(2), int64(2), 0},
		{int64(1), float64(2), -1},
		{float64(2), int64(1), 1},
		{float64(1), float64(2), -1},
		{float64(3), float64(2), 1},
		{float64(2), float64(2), 0},
		{"x", int64(1), 0},
	}
	for _, tc := range compareCases {
		if got := compareNumbers(tc.left, tc.right); got != tc.want {
			t.Fatalf("compareNumbers(%v, %v) = %d, want %d", tc.left, tc.right, got, tc.want)
		}
	}
	if compareFloat(1, 2) != -1 || compareFloat(2, 1) != 1 || compareFloat(2, 2) != 0 {
		t.Fatal("compareFloat mismatch")
	}

	value := aggregateValue{}
	value.add(AggregateMin, int64(5))
	value.add(AggregateMin, int64(3))
	if value.result(AggregateMin) != int64(3) {
		t.Fatalf("min = %v", value.result(AggregateMin))
	}
	value = aggregateValue{}
	value.add(AggregateMax, int64(5))
	value.add(AggregateMax, int64(7))
	if value.result(AggregateMax) != int64(7) {
		t.Fatalf("max = %v", value.result(AggregateMax))
	}
	value = aggregateValue{}
	value.add(AggregateSum, int64(2))
	value.add(AggregateSum, int64(3))
	if value.result(AggregateSum) != int64(5) {
		t.Fatalf("sum = %v", value.result(AggregateSum))
	}
	if (&aggregateValue{count: 4}).result(AggregateCount) != int64(4) {
		t.Fatal("count result mismatch")
	}
}

func TestAggregateErrorsTierA(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir()})
	ctx := context.Background()

	if _, err := engine.Aggregate(ctx, AggregateQuery{
		Signal:     SignalLogs,
		GroupBy:    []string{"not_a_field"},
		Aggregates: []AggregateSpec{{Op: AggregateCount}},
	}); err == nil {
		t.Fatal("expected unsupported group field error")
	}
	if _, err := engine.Aggregate(ctx, AggregateQuery{
		Signal:     SignalLogs,
		Aggregates: []AggregateSpec{{Op: AggregateSum, Field: "value"}},
	}); err == nil {
		t.Fatal("expected non-numeric field error")
	}
	if _, err := engine.Aggregate(ctx, AggregateQuery{
		Signal:     Signal("bogus"),
		Aggregates: []AggregateSpec{{Op: AggregateCount}},
	}); err == nil {
		t.Fatal("expected unknown signal error")
	}
}

func TestAggregateMetricAndTraceSignalsTierA(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	engine := New(NewMockS3Store(dir), Config{LocalCacheDir: t.TempDir(), ChunkDuration: time.Minute})
	ctx := context.Background()
	base := time.Date(2026, 5, 6, 7, 0, 0, 0, time.UTC)

	if err := engine.IngestMetrics(ctx, "chunk-metrics", []MetricRecord{
		{Timestamp: base, Service: "svc", MetricName: "cpu", Value: 1, Labels: map[string]string{"host": "a"}},
		{Timestamp: base.Add(time.Second), Service: "svc", MetricName: "cpu", Value: 3, Labels: map[string]string{"host": "a"}},
		{Timestamp: base.Add(2 * time.Second), Service: "svc", MetricName: "cpu", Value: 5, Labels: map[string]string{"host": "b"}},
	}); err != nil {
		t.Fatalf("ingest metrics: %v", err)
	}
	rows, err := engine.Aggregate(ctx, AggregateQuery{
		Signal:  SignalMetrics,
		From:    base.Add(-time.Minute),
		To:      base.Add(time.Minute),
		GroupBy: []string{"labels.host"},
		Aggregates: []AggregateSpec{
			{Op: AggregateCount},
			{Op: AggregateSum, Field: "value"},
			{Op: AggregateMin, Field: "value"},
			{Op: AggregateMax, Field: "value"},
		},
		Limit: 1,
	})
	if err != nil {
		t.Fatalf("aggregate metrics: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].Values["count"] != int64(2) {
		t.Fatalf("count = %v", rows[0].Values["count"])
	}

	if err := engine.IngestTraces(ctx, "chunk-traces", []SpanRecord{
		{Timestamp: base, EndTime: base.Add(time.Millisecond), TraceID: "t1", SpanID: "s1", Service: "svc", Name: "op", StatusCode: "OK", Attributes: map[string]string{"guardian.partition": "p1"}},
		{Timestamp: base.Add(time.Second), EndTime: base.Add(2 * time.Millisecond), TraceID: "t2", SpanID: "s2", Service: "svc", Name: "op", StatusCode: "ERR", Attributes: map[string]string{"guardian.partition": "p1"}},
	}); err != nil {
		t.Fatalf("ingest traces: %v", err)
	}
	rows, err = engine.Aggregate(ctx, AggregateQuery{
		Signal:     SignalTraces,
		From:       base.Add(-time.Minute),
		To:         base.Add(time.Minute),
		GroupBy:    []string{"partition", "status_code"},
		Aggregates: []AggregateSpec{{Op: AggregateCount}, {Op: AggregateMax, Field: "end_time"}},
	})
	if err != nil {
		t.Fatalf("aggregate traces: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("trace rows = %+v", rows)
	}

	// Default signal is logs; an empty query and full groups exercise the
	// default path and the log group helpers.
	if err := engine.IngestLogs(ctx, "chunk-logs", []LogRecord{
		{Timestamp: base, Service: "svc", Level: "info", RawMessage: "hello", Labels: map[string]string{"guardian.partition": "p1"}},
	}); err != nil {
		t.Fatalf("ingest logs: %v", err)
	}
	rows, err = engine.Aggregate(ctx, AggregateQuery{
		From:       base.Add(-time.Minute),
		To:         base.Add(time.Minute),
		GroupBy:    []string{"partition", "level"},
		Aggregates: []AggregateSpec{{Op: AggregateCount}, {Op: AggregateMin, Field: "timestamp"}},
	})
	if err != nil {
		t.Fatalf("aggregate logs: %v", err)
	}
	if len(rows) != 1 || rows[0].Values["count"] != int64(1) {
		t.Fatalf("log rows = %+v", rows)
	}
}
