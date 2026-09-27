package main

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/admission"
	"github.com/fastcode/lantern/internal/breaker"
	"github.com/fastcode/lantern/internal/cache"
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/fsquota"
	"github.com/fastcode/lantern/internal/metrics"
)

// Each component registers its own collectors on the daemon's shared
// registry; two components exporting the same series panics at boot. This
// test registers them all the way serve does.
func TestComponentMetricsShareOneRegistry(t *testing.T) {
	cfg, _, err := config.Resolve(config.Config{DataDir: t.TempDir()}, core.HostFacts{NumCPU: 8, MemTotal: 16 << 30})
	require.NoError(t, err)
	reg := prometheus.NewPedanticRegistry()

	_, err = admission.New(admission.LimitsFrom(cfg), fakeProbe{}, admission.Options{Registerer: reg}, nil)
	require.NoError(t, err)
	_, err = breaker.New(cfg.Breaker, breaker.Options{Registerer: reg}, nil)
	require.NoError(t, err)
	c, err := cache.New(cache.Options{Dir: t.TempDir(), Enabled: true, MaxLeasesPerRepo: cfg.Cache.MaxLeasesPerRepo}, fsquota.NewNoop(), nil, nil, reg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NotPanics(t, func() { metrics.New(reg) })

	_, err = reg.Gather()
	require.NoError(t, err)
}

type fakeProbe struct{}

func (fakeProbe) Facts(context.Context) (core.HostFacts, error) { return core.HostFacts{}, nil }
func (fakeProbe) PSI() (core.PSI, error)                        { return core.PSI{}, nil }
func (fakeProbe) Disk(string) (float64, int64, float64, error)  { return 10, 100 << 30, 90, nil }
