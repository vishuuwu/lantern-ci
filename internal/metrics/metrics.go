// Package metrics defines Lantern's Prometheus collectors (namespace
// "lantern"). The collectors are plain fields so the controller can update
// them directly; nothing here reads host state on its own.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const namespace = "lantern"

// Metrics holds the collectors only the controller can observe. Admission,
// breaker and cache export their own series (memory, disk, PSI,
// denials, breaker_open, cache_*), so they are deliberately absent here.
type Metrics struct {
	// Runners counts live runners by repo and state (starting|idle|busy).
	Runners *prometheus.GaugeVec
	// JobsTotal counts finished jobs by repo and result.
	JobsTotal *prometheus.CounterVec
	// JobDuration observes job wall time (runner assignment to finish).
	JobDuration *prometheus.HistogramVec
	// QueueWait observes the time from queueing on GitHub to runner assignment.
	QueueWait *prometheus.HistogramVec
	// WarmPoolHits counts jobs that landed on an already-idle warm-pool
	// runner instead of paying a cold start (spec.warmPool).
	WarmPoolHits *prometheus.CounterVec
	// WarmPoolSize is the idle warm-pool runners currently held ready.
	WarmPoolSize *prometheus.GaugeVec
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
		WarmPoolHits: f.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "warm_pool_hits_total",
			Help: "Jobs that started instantly on an already-idle spec.warmPool runner.",
		}, []string{"repo"}),
		WarmPoolSize: f.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "warm_pool_size",
			Help: "Idle spec.warmPool runners currently held ready.",
		}, []string{"repo"}),
	}
}

// ForgetRepo drops every series labelled with repo, so deleted repositories
// stop being exported.
func (m *Metrics) ForgetRepo(repo string) {
	l := prometheus.Labels{"repo": repo}
	m.Runners.DeletePartialMatch(l)
	m.JobsTotal.DeletePartialMatch(l)
	m.JobDuration.DeletePartialMatch(l)
	m.QueueWait.DeletePartialMatch(l)
	m.WarmPoolHits.DeletePartialMatch(l)
	m.WarmPoolSize.DeletePartialMatch(l)
}
