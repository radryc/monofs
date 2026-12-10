package sequencer

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	sequencerPushesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "monofs_sequencer_pushes_total",
		Help: "Commit intents by outcome.",
	}, []string{"outcome"})

	sequencerConflictsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "monofs_sequencer_conflicts_total",
		Help: "Commit intents rejected by OCC conflict detection.",
	})

	sequencerErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "monofs_sequencer_errors_total",
		Help: "Sequencer errors by kind.",
	}, []string{"kind"})

	sequencerQueueDepth = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "monofs_sequencer_wal_queue_depth",
		Help: "Intents waiting for group-commit WAL assignment.",
	})

	sequencerInflight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "monofs_sequencer_inflight_senders",
		Help: "Pushes currently registering or sending to the commit worker.",
	})

	sequencerBatchSize = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "monofs_sequencer_wal_batch_size",
		Help:    "Number of intents per group commit.",
		Buckets: []float64{1, 2, 4, 8, 16, 32, 64, 128, 256},
	})

	sequencerWALFlushDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "monofs_sequencer_wal_flush_seconds",
		Help:    "Time spent in WAL AppendBatch (including retries).",
		Buckets: prometheus.DefBuckets,
	})

	sequencerVerifyDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "monofs_sequencer_signature_verify_seconds",
		Help:    "Hybrid signature verification latency.",
		Buckets: []float64{0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01},
	})

	sequencerTrackedVersions = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "monofs_sequencer_tracked_versions",
		Help: "Total path versions held in OCC indexes.",
	})

	sequencerGenerationGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "monofs_sequencer_head_generation",
		Help: "Committed head generation per repo/branch.",
	}, []string{"repo", "branch"})
)
