package main

import (
	"context"
	"strings"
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

// The runtime is resolved twice at boot (config against docker facts, then
// the executor's preflight); status must report the privileged fallback once.
func TestStatusWarningsReportRuntimeOnce(t *testing.T) {
	for _, runtime := range []string{"", "privileged"} {
		cfg, warnings, err := config.Resolve(config.Config{Runner: config.Runner{Runtime: runtime}},
			core.HostFacts{NumCPU: 8, MemTotal: 16 << 30, DockerRuntimes: []string{"runc"}})
		require.NoError(t, err)
		require.NotEmpty(t, cfg.Runner.RuntimeWarnings, runtime)
		exec := []string{"runners use privileged Docker-in-Docker; install sysbox for unprivileged isolation"}

		got := statusWarnings(warnings, cfg.Runner.RuntimeWarnings, exec, "privileged")
		n := 0
		for _, w := range got {
			if strings.Contains(strings.ToLower(w), "privileged") {
				n++
			}
		}
		require.Equal(t, 1, n, "runtime %q: %q", runtime, got)

		// Without an executor verdict (docker down at boot) the config's
		// warning is all there is, so it stays.
		got = statusWarnings(warnings, cfg.Runner.RuntimeWarnings, nil, "")
		require.Subset(t, got, cfg.Runner.RuntimeWarnings)
	}
}

// The controller discovers these capabilities by type assertion (see
// docs/CONTRACT-CHANGES.md); a renamed method would silently disable them.
func TestProductionComponentsImplementOptionalCapabilities(t *testing.T) {
	var _ interface {
		Reclaim([]string) error
		SetRepoCacheLimits(string, int, int64)
	} = (*cache.Store)(nil)
	var _ interface{ Readopt(core.Ticket) core.Ticket } = (*admission.Admitter)(nil)
}
