package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/admission"
	"github.com/fastcode/lantern/internal/alert"
	"github.com/fastcode/lantern/internal/api"
	"github.com/fastcode/lantern/internal/breaker"
	"github.com/fastcode/lantern/internal/cache"
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/console"
	"github.com/fastcode/lantern/internal/controller"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/credentials"
	"github.com/fastcode/lantern/internal/executor"
	"github.com/fastcode/lantern/internal/fsquota"
	"github.com/fastcode/lantern/internal/github"
	"github.com/fastcode/lantern/internal/hostinfo"
	"github.com/fastcode/lantern/internal/metrics"
	"github.com/fastcode/lantern/internal/preflight"
	"github.com/fastcode/lantern/internal/store"
)

// socketGroup is given read/write access to the control socket when it exists,
// so operators in that group can use lanternctl without root.
const socketGroup = "lantern"

// serve wires every component and runs until ctx is cancelled. Shutdown
// order is the reverse of construction; running job containers are left
// alone and re-adopted on the next start.
func serve(ctx context.Context, configPath string) error {
	bootLog := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	res, err := resolveConfig(ctx, configPath, bootLog)
	if err != nil {
		return err
	}
	cfg := res.cfg
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	logger.Info("starting lanternd", "version", version, "commit", commit, "config", describePath(configPath))
	for _, w := range res.warnings {
		logger.Warn("config", "warning", w)
	}

	for _, dir := range []string{cfg.DataDir, cfg.JobsDir, cfg.CacheDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	var quota core.Quota = fsquota.NewNoop()
	if cfg.Disk.Quota == config.QuotaXFS {
		quota = fsquota.Detect(cfg.DataDir, logger)
		if !quota.Supported() {
			logger.Warn("xfs project quota unavailable; per-job disk limits are off", "dataDir", cfg.DataDir)
		}
	}

	st, err := store.New(ctx, cfg.StateDB, store.Options{}, logger.With("component", "store"))
	if err != nil {
		return err
	}
	defer st.Close()

	creds, err := credentials.New(credentials.Options{
		Dir:     cfg.CredentialsDir,
		KeyFile: filepath.Join(filepath.Dir(cfg.CredentialsDir), "credentials.key"),
	}, logger.With("component", "credentials"))
	if err != nil {
		return err
	}

	// SliceLimiter writes memory.high/memory.max straight to the CI slice's
	// cgroup so already-running jobs are squeezed within seconds of the
	// elastic ceiling shrinking, not just refused at admission. Root is ""
	// (the real filesystem); a missing capability degrades to a logged
	// warning and the static floor (see internal/admission.tickElastic).
	sliceLimiter := hostinfo.NewSliceLimiter("", cfg.Resources.Slice, logger.With("component", "admission"))
	adm, err := admission.New(admission.LimitsFrom(cfg), res.probe, sliceLimiter, admission.Options{Registerer: reg}, logger.With("component", "admission"))
	if err != nil {
		return err
	}
	brk, err := breaker.New(cfg.Breaker, breaker.Options{Registerer: reg}, logger.With("component", "breaker"))
	if err != nil {
		return err
	}
	alerter := alert.New(cfg.Alerts, alert.Options{}, logger.With("component", "alert"))
	defer alerter.Close()

	exec, err := executor.New(executor.Options{
		DockerHost:     cfg.Runner.DockerHost,
		JobsDir:        cfg.JobsDir,
		Slice:          cfg.Resources.Slice,
		CPUSet:         cfg.Resources.CPUs,
		Runtime:        cfg.Runner.Runtime,
		Network:        cfg.Runner.Network,
		MirrorNetwork:  cfg.Runner.MirrorNetwork,
		RegistryMirror: cfg.Runner.RegistryMirror,
		NpmMirror:      cfg.Runner.NpmMirror,
		PipMirror:      cfg.Runner.PipMirror,
		OOMScoreAdj:    cfg.Resources.OOMScoreAdj,
		StopGrace:      cfg.Runner.StopGrace,
		IdleTimeout:    cfg.Runner.IdleTimeout,
		MaxJobDuration: cfg.Runner.MaxJobDuration,
		ExtraEnv:       cfg.Runner.ExtraEnv,
		MemoryUsage:    res.probe.ContainerMemoryUsage,
		Instance:       cfg.Instance,
	}, quota, nil, logger.With("component", "executor"))
	if err != nil {
		return err
	}
	defer exec.Close()
	if err := exec.Preflight(ctx); err != nil {
		logger.Error("executor preflight failed; runners cannot start until this is fixed", "err", err)
	}

	var sharedImageStore string
	if cfg.Cache.SharedImages.Enabled {
		sharedImageStore = cfg.Cache.SharedImages.Dir
	}
	cacheStore, err := cache.New(cache.Options{
		Dir:              cfg.CacheDir,
		Enabled:          cfg.Cache.Enabled,
		MaxLeasesPerRepo: cfg.Cache.MaxLeasesPerRepo,
		MaxBytesPerRepo:  cfg.Cache.MaxBytesPerRepo,
		MaxTotalBytes:    cfg.Cache.MaxTotalBytes,
		TTL:              cfg.Cache.TTL,
		SharedImageStore: sharedImageStore,
	}, quota, nil, logger.With("component", "cache"), reg)
	if err != nil {
		return err
	}
	defer cacheStore.Close()

	userAgent := "lantern/" + version
	ghFactory := github.Factory(&http.Client{Timeout: 30 * time.Second}, userAgent, logger.With("component", "github"))
	pf, err := preflight.New(preflight.Options{GitHubFactory: ghFactory}, logger.With("component", "preflight"))
	if err != nil {
		return err
	}

	var consoleKeys *console.KeyStore
	if cfg.Console.Addr != "" {
		consoleKeys, err = console.OpenKeyStore(cfg.Console.KeyFile, console.KeyStoreOptions{}, logger.With("component", "console"))
		if err != nil {
			// The console is optional: CI keeps running without it.
			logger.Error("web console disabled", "err", err)
		}
	}

	settings := controller.SettingsFromConfig(cfg, res.facts, statusWarnings(res.warnings, cfg.Runner.RuntimeWarnings, exec.Warnings(), exec.ResolvedRuntime()), version)
	settings.Runtime = exec.ResolvedRuntime()
	if consoleKeys != nil {
		settings.ConsoleURL = consoleURL(cfg.Console.Addr)
	}
	ctrl, err := controller.New(controller.Deps{
		Store:           st,
		Creds:           creds,
		Admitter:        adm,
		Breaker:         brk,
		Executor:        exec,
		Cache:           cacheStore,
		Alerter:         alerter,
		Preflight:       pf,
		GitHubFactory:   ghFactory,
		ScaleSetFactory: controller.NewScaleSetFactory(version),
		Metrics:         metrics.New(reg),
		Logger:          logger.With("component", "controller"),
	}, settings)
	if err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var ready atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	goRun := func(name string, fn func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				errs <- fmt.Errorf("%s: %w", name, err)
			}
		}()
	}

	goRun("admission", adm.Run)
	goRun("controller", ctrl.Run)
	apiSrv := api.NewServer(ctrl, logger.With("component", "api"))
	if consoleKeys != nil {
		consoleSrv, err := console.New(console.Options{
			Control: ctrl,
			Keys:    consoleKeys,
			Assets:  console.Assets(),
			Logger:  logger.With("component", "console"),
		})
		if err != nil {
			return err
		}
		apiSrv.SetConsoleKeys(consoleKeys)
		// Not goRun: a console that cannot listen (port taken) must not
		// take the runner service down with it.
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := consoleSrv.Serve(runCtx, cfg.Console.Addr); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("web console stopped", "addr", cfg.Console.Addr, "err", err)
				apiSrv.SetConsoleKeys(nil)
			}
		}()
	}
	goRun("api", func(ctx context.Context) error {
		return apiSrv.ServeUnix(ctx, cfg.Socket, 0o660, lookupGID(socketGroup))
	})
	if cfg.MetricsAddr != "" {
		goRun("metrics", func(ctx context.Context) error {
			return serveHTTP(ctx, cfg.MetricsAddr, api.MetricsHandler(reg, func() error {
				if !ready.Load() {
					return errors.New("starting")
				}
				return nil
			}))
		})
	}

	applyReposDir(runCtx, ctrl, cfg.ReposDir, logger)
	ready.Store(true)
	logger.Info("lanternd ready", "socket", cfg.Socket, "metrics", cfg.MetricsAddr, "console", settings.ConsoleURL, "runtime", settings.Runtime)

	var runErr error
	select {
	case <-ctx.Done():
		logger.Info("shutting down; running jobs are left to finish and will be re-adopted")
	case runErr = <-errs:
		logger.Error("component failed; shutting down", "err", runErr)
	}
	cancel()
	wg.Wait()
	return runErr
}

// statusWarnings merges config and executor warnings for status. Once the
// executor has resolved the runtime against live docker it reports the
// runtime itself (e.g. the privileged fallback), so the config's guess about
// the same fact is dropped instead of being shown twice.
func statusWarnings(configWarnings, configRuntimeWarnings, execWarnings []string, execRuntime string) []string {
	out := slices.Clone(configWarnings)
	if execRuntime != "" {
		out = slices.DeleteFunc(out, func(w string) bool { return slices.Contains(configRuntimeWarnings, w) })
	}
	return append(out, execWarnings...)
}

// applyReposDir applies Repository manifests found in dir at boot, so a host
// can be configured declaratively (GitOps) without calling lanternctl.
func applyReposDir(ctx context.Context, ctrl core.Control, dir string, logger *slog.Logger) {
	if dir == "" {
		return
	}
	if _, err := os.Stat(dir); err != nil {
		return
	}
	manifests, err := v1alpha1.ReadManifests([]string{dir}, nil)
	if errors.Is(err, v1alpha1.ErrNoManifests) {
		logger.Debug("repos dir has no manifests", "dir", dir) // the packaged default
		return
	}
	if err != nil {
		logger.Warn("repos dir unreadable", "dir", dir, "err", err)
		return
	}
	for _, m := range manifests {
		if m.Err == nil {
			_, m.Err = ctrl.Apply(ctx, m.Repo)
		}
		if m.Err != nil {
			logger.Error("repos dir: apply failed", "source", m.Source, "err", m.Err)
			continue
		}
		logger.Info("repos dir: applied", "source", m.Source, "repository", m.Repo.Metadata.Name)
	}
}

func serveHTTP(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errc:
		return err
	}
}

// consoleURL is the address to open in a browser for listen address addr.
func consoleURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func lookupGID(name string) int {
	g, err := user.LookupGroup(name)
	if err != nil {
		return -1
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return -1
	}
	return gid
}
