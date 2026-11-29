package logengine

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	logengineSearchIndexBuildTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "monofs",
		Subsystem: "logengine",
		Name:      "search_index_build_total",
		Help:      "Total encrypted search index build attempts, by operation and result.",
	}, []string{"op", "status"})

	logengineSearchIndexBuildDurationSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "monofs",
		Subsystem: "logengine",
		Name:      "search_index_build_duration_seconds",
		Help:      "Duration of encrypted search index builds, by operation.",
		Buckets:   prometheus.DefBuckets,
	}, []string{"op"})

	logengineSearchPlanTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "monofs",
		Subsystem: "logengine",
		Name:      "search_plan_total",
		Help:      "Encrypted search query plans, by filter kind and safety result.",
	}, []string{"kind", "result"})

	logengineSearchCandidatesTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "monofs",
		Subsystem: "logengine",
		Name:      "search_candidates_total",
		Help:      "Total candidate rows returned by encrypted search segments.",
	})

	logengineSearchFallbackTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "monofs",
		Subsystem: "logengine",
		Name:      "search_fallback_total",
		Help:      "Total encrypted search candidate lookups that fell back to scanning, by reason.",
	}, []string{"reason"})

	logengineSearchQueryDurationSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "monofs",
		Subsystem: "logengine",
		Name:      "search_query_duration_seconds",
		Help:      "Duration of encrypted search candidate lookups, by result.",
		Buckets:   prometheus.DefBuckets,
	}, []string{"result"})
)
