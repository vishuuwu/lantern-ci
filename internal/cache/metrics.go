package cache

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	hits   *prometheus.CounterVec
	misses *prometheus.CounterVec
	bytes  *bytesCollector
}

func newMetrics(s *Store) *metrics {
	return &metrics{
		hits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "lantern",
			Name:      "cache_hits_total",
			Help:      "Jobs that received a warm (previously used) cache lease.",
		}, []string{"repo"}),
		misses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "lantern",
			Name:      "cache_misses_total",
			Help:      "Jobs that received a fresh cache lease or none at all.",
		}, []string{"repo"}),
		bytes: &bytesCollector{
			store: s,
			desc: prometheus.NewDesc("lantern_cache_bytes",
				"Measured size of each repository's cache lease pool.", []string{"repo"}, nil),
		},
	}
}

func (m *metrics) register(reg prometheus.Registerer) error {
	return errors.Join(reg.Register(m.hits), reg.Register(m.misses), reg.Register(m.bytes))
}

// bytesCollector reports cache_bytes from the index at scrape time, so
// repositories whose pools disappear stop being exported.
type bytesCollector struct {
	store *Store
	desc  *prometheus.Desc
}

func (c *bytesCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *bytesCollector) Collect(ch chan<- prometheus.Metric) {
	for repo, n := range c.store.Usage() {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(n), repo)
	}
}
