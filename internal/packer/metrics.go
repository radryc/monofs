package packer

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	packerEnqueued = promauto.NewCounter(prometheus.CounterOpts{
		Name: "monofs_packer_commits_enqueued_total",
		Help: "Commit records accepted by the packer.",
	})

	packerDropped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "monofs_packer_commits_dropped_total",
		Help: "Commit records dropped because the inbound queue was full.",
	})

	packerQueueDepth = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "monofs_packer_queue_depth",
		Help: "Commit records waiting in the inbound queue.",
	})

	packerBatchesApplied = promauto.NewCounter(prometheus.CounterOpts{
		Name: "monofs_packer_batches_applied_total",
		Help: "Coalesced batches fully applied across every shard.",
	})

	packerApplyFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "monofs_packer_batches_failed_total",
		Help: "Coalesced batches that failed and were requeued.",
	})

	packerMaterializedGen = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "monofs_packer_materialized_generation",
		Help: "Highest contiguous materialized generation per repo/branch.",
	}, []string{"repo", "branch"})

	packerWorkerQueueDepth = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "monofs_packer_worker_queue_depth",
		Help: "Shard worker queue depth by node.",
	}, []string{"node"})
)
