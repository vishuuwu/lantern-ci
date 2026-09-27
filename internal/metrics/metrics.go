// Package metrics defines Lantern's Prometheus collectors (namespace
// "lantern"). The collectors are plain fields so the controller can update
// them directly; nothing here reads host state on its own.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const namespace = "lantern"

// Metrics holds every collector named in SPEC.md.
type Metrics struct {
	// Runners counts live runners by repo and state (starting|idle|busy).
	Runners *prometheus.GaugeVec
	// AdmissionDenials counts refused runner starts by normalised reason.
	AdmissionDenials *prometheus.CounterVec
	// MemoryReservedBytes is the sum of admitted memory reservations.
	MemoryReservedBytes prometheus.Gauge
	// MemoryBudgetBytes is the admission ceiling.
	MemoryBudgetBytes prometheus.Gauge
	// DiskUsedRatio is the data volume usage in [0,1].
	DiskUsedRatio prometheus.Gauge
	// PSISomeAvg10 is /proc/pressure "some avg10" per resource (cpu|memory|io).
	PSISomeAvg10 *prometheus.GaugeVec
	// BreakerOpen is 1 while a repository's circuit breaker is open.
	BreakerOpen *prometheus.GaugeVec
	// JobsTotal counts finished jobs by repo and result.
	JobsTotal *prometheus.CounterVec
	// JobDuration observes job wall time (runner assignment to finish).
	JobDuration *prometheus.HistogramVec
	// QueueWait observes the time from queueing on GitHub to runner assignment.
	QueueWait *prometheus.HistogramVec
	// CacheBytes is the warm-cache pool size per repo.
	CacheBytes *prometheus.GaugeVec
	// CacheHits counts runners started with a warm (non-fresh) cache lease.
	CacheHits *prometheus.CounterVec
}

// New creates the collectors and registers them with reg. A nil reg creates
// unregistered collectors, which is convenient in tests.
func New(reg prometheus.Registerer) *Metrics {
	f := promauto.With(reg)
	return &Metrics{
		Runners: f.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "runners",
			Help: "Live runners by repository and state.",
		}, []string{"repo", "state"}),
		AdmissionDenials: f.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "admission_denials_total",
			Help: "Runner starts refused by admission, by reason.",
		}, []string{"reason"}),
		MemoryReservedBytes: f.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "memory_reserved_bytes",
			Help: "Sum of memory reservations of admitted runners.",
		}),
		MemoryBudgetBytes: f.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "memory_budget_bytes",
			Help: "Admission ceiling for summed memory reservations.",
		}),
		DiskUsedRatio: f.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "disk_used_ratio",
			Help: "Used fraction of the CI data volume.",
		}),
		PSISomeAvg10: f.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "psi_some_avg10",
			Help: "Pressure stall information, some avg10 percentage.",
		}, []string{"resource"}),
		BreakerOpen: f.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "breaker_open",
			Help: "1 while the repository's infrastructure circuit breaker is open.",
		}, []string{"repo"}),
		JobsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "jobs_total",
			Help: "Jobs finished on Lantern runners, by result.",
		}, []string{"repo", "result"}),
		JobDuration: f.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "job_duration_seconds",
			Help:    "Job duration from runner assignment to completion.",
			Buckets: []float64{30, 60, 120, 300, 600, 900, 1200, 1800, 2700, 3600, 5400, 7200, 10800, 21600},
		}, []string{"repo"}),
		QueueWait: f.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "queue_wait_seconds",
			Help:    "Time from a job being queued on GitHub to a Lantern runner picking it up.",
			Buckets: []float64{1, 2, 5, 10, 20, 30, 60, 120, 300, 600, 1800, 3600},
		}, []string{"repo"}),
		CacheBytes: f.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "cache_bytes",
			Help: "Bytes held by the repository's warm-cache pool.",
		}, []string{"repo"}),
		CacheHits: f.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "cache_hits_total",
			Help: "Runners started with a warm cache lease.",
		}, []string{"repo"}),
	}
}

// ForgetRepo drops every series labelled with repo, so deleted repositories
// stop being exported.
func (m *Metrics) ForgetRepo(repo string) {
	l := prometheus.Labels{"repo": repo}
	m.Runners.DeletePartialMatch(l)
	m.BreakerOpen.DeletePartialMatch(l)
	m.JobsTotal.DeletePartialMatch(l)
	m.JobDuration.DeletePartialMatch(l)
	m.QueueWait.DeletePartialMatch(l)
	m.CacheBytes.DeletePartialMatch(l)
	m.CacheHits.DeletePartialMatch(l)
}
