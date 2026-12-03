package logengine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDiscoverServicesUsesChunkManifests(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "logengine_service_discovery_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)
	backend := NewMockS3Store(filepath.Join(tmpDir, "remote"))
	engine := New(backend, Config{LocalCacheDir: filepath.Join(tmpDir, "cache"), ChunkDuration: 5 * time.Minute})
	base := time.Now().UTC().Add(-time.Minute)

	if err := engine.IngestLogs(context.Background(), "chunk-logs", []LogRecord{
		{Timestamp: base.Add(-2 * time.Minute), Tenant: "default", Service: "api", Level: "ERROR", Labels: map[string]string{"guardian.partition": "div-a-orders", "guardian.asset.type": "Compute"}},
		{Timestamp: base.Add(-2 * time.Minute), Tenant: "default", Service: "api", Labels: map[string]string{"guardian.partition": "div-a-orders", "guardian.asset.type": "Compute"}},
	}); err != nil {
		t.Fatalf("IngestLogs: %v", err)
	}
	if err := engine.IngestMetrics(context.Background(), "chunk-metrics", []MetricRecord{
		{Timestamp: base.Add(-2 * time.Minute), Tenant: "default", Service: "worker", MetricName: "cpu", Value: 1, Labels: map[string]string{"guardian.partition": "div-a-orders", "guardian.asset.type": "Database"}},
	}); err != nil {
		t.Fatalf("IngestMetrics: %v", err)
	}
	if err := engine.IngestTraces(context.Background(), "chunk-traces", []SpanRecord{
		{Timestamp: base.Add(-2 * time.Minute), Tenant: "default", EndTime: base.Add(-2*time.Minute + time.Second), TraceID: "t1", SpanID: "s1", Service: "api", Name: "GET /", Attributes: map[string]string{"guardian.partition": "div-a-orders"}},
	}); err != nil {
		t.Fatalf("IngestTraces: %v", err)
	}
	if err := engine.IngestLogs(context.Background(), "chunk-old", []LogRecord{
		{Timestamp: base.Add(-2 * time.Hour), Tenant: "default", Service: "old-service", Labels: map[string]string{"guardian.partition": "div-a-orders"}},
	}); err != nil {
		t.Fatalf("IngestLogs(old): %v", err)
	}

	from := base.Add(-30 * time.Minute)
	to := base.Add(time.Minute)
	services, complete, err := engine.DiscoverServices(context.Background(), "default", from, to, nil)
	if err != nil {
		t.Fatalf("DiscoverServices: %v", err)
	}
	if !complete {
		t.Fatal("expected a complete discovery result")
	}
	byName := map[string]DiscoveredService{}
	for _, service := range services {
		byName[service.Service] = service
	}
	if len(services) != 2 {
		t.Fatalf("services = %#v", services)
	}
	api := byName["api"]
	if len(api.Signals) != 2 || !containsString(api.Signals, string(SignalLogs)) || !containsString(api.Signals, string(SignalTraces)) {
		t.Fatalf("api signals = %#v", api.Signals)
	}
	if len(api.Partitions) != 1 || api.Partitions[0] != "div-a-orders" {
		t.Fatalf("api partitions = %#v", api.Partitions)
	}
	if api.AssetType != "Compute" || api.LogCount != 2 || api.ErrorCount != 1 || api.TraceCount != 1 {
		t.Fatalf("api discovery metadata = %+v", api)
	}
	if worker := byName["worker"]; worker.AssetType != "Database" || worker.MetricSeries != 1 {
		t.Fatalf("worker discovery metadata = %+v", worker)
	}
	if _, ok := byName["old-service"]; ok {
		t.Fatalf("old service included: %#v", services)
	}

	metrics, _, err := engine.DiscoverServices(context.Background(), "default", from, to, []Signal{SignalMetrics})
	if err != nil {
		t.Fatalf("DiscoverServices(metrics): %v", err)
	}
	if len(metrics) != 1 || metrics[0].Service != "worker" {
		t.Fatalf("metrics services = %#v", metrics)
	}

	otherTenant, _, err := engine.DiscoverServices(context.Background(), "other", from, to, nil)
	if err != nil {
		t.Fatalf("DiscoverServices(other tenant): %v", err)
	}
	if len(otherTenant) != 0 {
		t.Fatalf("other tenant services = %#v", otherTenant)
	}

	scoped := WithQueryScope(context.Background(), QueryScope{Partitions: []string{"div-b-inventory"}, Restricted: true})
	scopedServices, _, err := engine.DiscoverServices(scoped, "default", from, to, nil)
	if err != nil {
		t.Fatalf("DiscoverServices(scoped): %v", err)
	}
	if len(scopedServices) != 0 {
		t.Fatalf("scoped services = %#v, want none", scopedServices)
	}
}
