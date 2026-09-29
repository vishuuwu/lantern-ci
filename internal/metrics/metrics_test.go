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
	m.JobsTotal.WithLabelValues("r", "succeeded").Inc()
	m.JobDuration.WithLabelValues("r").Observe(10)
	m.QueueWait.WithLabelValues("r").Observe(1)
	m.WarmPoolHits.WithLabelValues("r").Inc()
	m.WarmPoolSize.WithLabelValues("r").Set(2)

	families, err := reg.Gather()
	require.NoError(t, err)
	var names []string
	for _, f := range families {
		names = append(names, f.GetName())
	}
	require.ElementsMatch(t, []string{
		"lantern_runners",
		"lantern_jobs_total",
		"lantern_job_duration_seconds",
		"lantern_queue_wait_seconds",
		"lantern_warm_pool_hits_total",
		"lantern_warm_pool_size",
	}, names)
}

func TestNilRegistererAndForgetRepo(t *testing.T) {
	m := New(nil)
	m.JobsTotal.WithLabelValues("a", "failed").Inc()
	m.JobsTotal.WithLabelValues("b", "failed").Inc()
	m.Runners.WithLabelValues("a", "idle").Set(2)
	m.WarmPoolHits.WithLabelValues("a").Inc()
	m.WarmPoolSize.WithLabelValues("a").Set(1)

	m.ForgetRepo("a")
	require.Equal(t, 1, count(m.JobsTotal))
	require.Equal(t, 0, count(m.Runners))
	require.Equal(t, 0, count(m.WarmPoolHits))
	require.Equal(t, 0, count(m.WarmPoolSize))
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
