package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestNewRegistersSpecNames(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	m := New(reg)

	m.Runners.WithLabelValues("r", "busy").Set(1)
	m.AdmissionDenials.WithLabelValues("memory budget").Inc()
	m.MemoryReservedBytes.Set(1)
	m.MemoryBudgetBytes.Set(2)
	m.DiskUsedRatio.Set(0.5)
	m.PSISomeAvg10.WithLabelValues("io").Set(3)
	m.BreakerOpen.WithLabelValues("r").Set(1)
	m.JobsTotal.WithLabelValues("r", "succeeded").Inc()
	m.JobDuration.WithLabelValues("r").Observe(10)
	m.QueueWait.WithLabelValues("r").Observe(1)
	m.CacheBytes.WithLabelValues("r").Set(100)
	m.CacheHits.WithLabelValues("r").Inc()

	families, err := reg.Gather()
	require.NoError(t, err)
	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	require.ElementsMatch(t, []string{
		"lantern_runners",
		"lantern_admission_denials_total",
		"lantern_memory_reserved_bytes",
		"lantern_memory_budget_bytes",
		"lantern_disk_used_ratio",
		"lantern_psi_some_avg10",
		"lantern_breaker_open",
		"lantern_jobs_total",
		"lantern_job_duration_seconds",
		"lantern_queue_wait_seconds",
		"lantern_cache_bytes",
		"lantern_cache_hits_total",
	}, names)
}

func TestNilRegistererAndForgetRepo(t *testing.T) {
	m := New(nil)
	m.JobsTotal.WithLabelValues("a", "failed").Inc()
	m.JobsTotal.WithLabelValues("b", "failed").Inc()
	m.Runners.WithLabelValues("a", "idle").Set(2)

	m.ForgetRepo("a")
	require.Equal(t, 1, count(m.JobsTotal))
	require.Equal(t, 0, count(m.Runners))
}

func count(c prometheus.Collector) int {
	ch := make(chan prometheus.Metric, 64)
	c.Collect(ch)
	close(ch)
	n := 0
	for range ch {
		n++
	}
	return n
}
