package policy

import (
	"testing"

	"github.com/radryc/monofs/pkg/authz"
)

func TestMetricsScope(t *testing.T) {
	const yaml = `
version: 1
defaults:
  partitions: deny
  metrics: deny
selectors:
  payments: { labels: { team: payments } }
groups:
  all-metrics:
    partitions: ["*"]
    metrics: ["*"]
    role: viewer
  payments-metrics:
    partitions: [payments]
    metrics: [payments]
    role: viewer
  no-metrics:
    partitions: [payments]
    role: viewer
users:
  admin@acme.com:
    partitions: ["*"]
    metrics: ["*"]
    role: admin
`
	p := compileTestPolicy(t, yaml, testCatalog())

	all := authz.Identity{Subject: "all", Groups: []string{"all-metrics"}}
	if !p.CanReadMetrics(all, "k8s-other") {
		t.Fatal("all-metrics should read metrics for k8s-other")
	}

	// The payments selector resolves to the two team=payments partitions.
	pay := authz.Identity{Subject: "pay", Groups: []string{"payments-metrics"}}
	if !p.CanReadMetrics(pay, "aws-x") {
		t.Fatal("payments-metrics should read aws-x")
	}
	if !p.CanReadMetrics(pay, "k8s-z") {
		t.Fatal("payments-metrics should read k8s-z")
	}
	if p.CanReadMetrics(pay, "k8s-other") {
		t.Fatal("payments-metrics must not read k8s-other")
	}

	none := authz.Identity{Subject: "none", Groups: []string{"no-metrics"}}
	if p.CanReadMetrics(none, "aws-x") {
		t.Fatal("no-metrics must not read metrics")
	}

	admin := authz.Identity{Subject: "admin", Email: "admin@acme.com"}
	if !p.CanReadMetrics(admin, "k8s-other") {
		t.Fatal("admin should read all metrics")
	}

	names, allWild := p.VisibleMetricsPartitions(pay)
	if allWild || len(names) != 2 {
		t.Fatalf("visible metrics = %v all=%v, want 2 partitions", names, allWild)
	}
}

func TestMetricsDefaultAllow(t *testing.T) {
	const yaml = `
version: 1
defaults:
  partitions: deny
  metrics: allow
users:
  viewer@acme.com:
    partitions: [aws-x]
`
	p := compileTestPolicy(t, yaml, testCatalog())
	id := authz.Identity{Subject: "viewer", Email: "viewer@acme.com"}
	if !p.CanReadMetrics(id, "k8s-other") {
		t.Fatal("metrics: allow should permit partitions without an explicit grant")
	}
}
