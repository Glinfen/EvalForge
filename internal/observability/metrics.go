// Package observability owns the shared registry. Export binding is TASK-13.
package observability

import "github.com/prometheus/client_golang/prometheus"

type Metrics struct {
	Registry                               *prometheus.Registry
	QueueWait                              prometheus.Histogram
	ActiveOwners, CleanupRequired, Orphans prometheus.Gauge
	Adoptions                              prometheus.Counter
	StopDuration                           prometheus.Histogram
	TraceEvents                            *prometheus.CounterVec
	SpoolBytes                             prometheus.Gauge
	TraceCommit, TraceQuery                prometheus.Histogram
	ArtifactFailures                       prometheus.Counter
}

func New() *Metrics {
	m := &Metrics{Registry: prometheus.NewRegistry(),
		QueueWait:        prometheus.NewHistogram(prometheus.HistogramOpts{Name: "acp_execution_queue_wait_seconds", Help: "Time before an owner is first admitted.", Buckets: []float64{.1, 1, 5, 30, 60, 300, 1800}}),
		ActiveOwners:     prometheus.NewGauge(prometheus.GaugeOpts{Name: "acp_execution_active_owners", Help: "Shared v1/v2 owner occupancy, including unresolved resources."}),
		CleanupRequired:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "acp_execution_cleanup_required", Help: "Owners requiring confirmed resource cleanup."}),
		Orphans:          prometheus.NewGauge(prometheus.GaugeOpts{Name: "acp_execution_orphan_owners", Help: "Observed owners without matching active database state."}),
		Adoptions:        prometheus.NewCounter(prometheus.CounterOpts{Name: "acp_execution_adoptions_total", Help: "Existing owner reservations adopted at startup."}),
		StopDuration:     prometheus.NewHistogram(prometheus.HistogramOpts{Name: "acp_execution_stop_seconds", Help: "Duration of physical stop confirmation.", Buckets: []float64{.1, 1, 5, 10, 25, 60, 90}}),
		TraceEvents:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "acp_trace_events_total", Help: "Committed new/duplicate events and rejected integrity conflicts."}, []string{"outcome"}),
		SpoolBytes:       prometheus.NewGauge(prometheus.GaugeOpts{Name: "acp_trace_spool_bytes", Help: "Bytes of spool files in the latest collection scan."}),
		TraceCommit:      prometheus.NewHistogram(prometheus.HistogramOpts{Name: "acp_trace_commit_seconds", Help: "AppendTraceBatch call through transaction commit."}),
		TraceQuery:       prometheus.NewHistogram(prometheus.HistogramOpts{Name: "acp_trace_query_seconds", Help: "Trace event/node query latency."}),
		ArtifactFailures: prometheus.NewCounter(prometheus.CounterOpts{Name: "acp_artifact_publish_failures_total", Help: "Failed artifact publication or registration attempts."}),
	}
	m.Registry.MustRegister(m.QueueWait, m.ActiveOwners, m.CleanupRequired, m.Orphans, m.Adoptions, m.StopDuration)
	m.Registry.MustRegister(m.TraceEvents, m.SpoolBytes, m.TraceCommit, m.TraceQuery, m.ArtifactFailures)
	return m
}

var Default = New()
