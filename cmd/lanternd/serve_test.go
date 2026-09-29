package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/admission"
	"github.com/fastcode/lantern/internal/breaker"
	"github.com/fastcode/lantern/internal/cache"
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/console"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/fsquota"
	"github.com/fastcode/lantern/internal/metrics"
	"github.com/fastcode/lantern/internal/store"
)

// Each component registers its own collectors on the daemon's shared
// registry; two components exporting the same series panics at boot. This
// test registers them all the way serve does.
func TestComponentMetricsShareOneRegistry(t *testing.T) {
	cfg, _, err := config.Resolve(config.Config{DataDir: t.TempDir()}, core.HostFacts{NumCPU: 8, MemTotal: 16 << 30})
	require.NoError(t, err)
	reg := prometheus.NewPedanticRegistry()

	_, err = admission.New(admission.LimitsFrom(cfg), fakeProbe{}, nil, admission.Options{Registerer: reg}, nil)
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
	var _ interface {
		SetRunnerJobResult(context.Context, string, string) error
	} = (*store.Store)(nil)
}

// An empty repos.d is the packaged default and must not warn at every
// boot; an unreadable one still does.
func TestApplyReposDirLogLevels(t *testing.T) {
	logAt := func(dir string) string {
		var buf bytes.Buffer
		applyReposDir(context.Background(), nil, dir, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		return buf.String()
	}

	empty := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(empty, "README"), []byte("put manifests here"), 0o644))
	out := logAt(empty)
	require.Contains(t, out, "level=DEBUG")
	require.NotContains(t, out, "level=WARN")

	bad := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bad, "app.yaml"), nil, 0o000))
	if os.Getuid() != 0 { // root reads it anyway
		out = logAt(bad)
		require.Contains(t, out, "level=WARN")
		require.Contains(t, out, "repos dir unreadable")
	}
}

func TestConsoleURL(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:9480": "http://127.0.0.1:9480",
		"0.0.0.0:9480":   "http://127.0.0.1:9480",
		":9480":          "http://127.0.0.1:9480",
		"[::1]:8080":     "http://[::1]:8080",
		"[::]:8080":      "http://127.0.0.1:8080",
		"lantern.lan:80": "http://lantern.lan:80",
		"garbage":        "",
	} {
		require.Equal(t, want, consoleURL(addr), addr)
	}
}

func TestDefaultConsoleKeyWorksWithReadOnlyEtc(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	etc := filepath.Join(t.TempDir(), "etc")
	creds := filepath.Join(etc, "credentials")
	require.NoError(t, os.MkdirAll(creds, 0o755))
	require.NoError(t, os.Chmod(etc, 0o555)) // like /etc/lantern under ProtectSystem=strict
	t.Cleanup(func() { os.Chmod(etc, 0o755) })

	ks, err := console.OpenKeyStore(config.DefaultConsoleKeyFile(creds), console.KeyStoreOptions{}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(creds, "console.key"), ks.Path())
}
