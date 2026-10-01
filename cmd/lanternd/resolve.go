package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"

	"github.com/docker/docker/client"

	"github.com/fastcode/lantern/internal/admission"
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/hostinfo"
)

var _ admission.SliceMemoryProber = (*hostinfo.Probe)(nil)
var _ admission.MemAvailableProber = (*hostinfo.Probe)(nil)
var _ admission.SliceLimiter = (*hostinfo.SliceLimiter)(nil)
var _ admission.DeviceResolver = (*hostinfo.Probe)(nil)
var _ admission.DeviceIOProber = (*hostinfo.Probe)(nil)

const (
	defaultDataDir = "/var/lib/lantern"
	defaultSlice   = "lantern.slice"
)

type resolved struct {
	cfg      config.Resolved
	facts    core.HostFacts
	warnings []string
	probe    *hostinfo.Probe
}

// resolveConfig loads lantern.yaml (absent = defaults), probes the host and
// resolves every auto value. Docker facts are best effort: without docker the
// runtime falls back per config.Resolve and a warning is returned.
func resolveConfig(ctx context.Context, path string, logger *slog.Logger) (resolved, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	raw, err := config.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		raw, err = config.Config{}, nil
	}
	if err != nil {
		return resolved{}, fmt.Errorf("load %s: %w", path, err)
	}
	if err := raw.Validate(); err != nil {
		return resolved{}, fmt.Errorf("%s: %w", path, err)
	}

	// The probe must know the data dir and slice before Resolve, so take them
	// from the raw config with the same defaults Resolve applies.
	dataDir := firstNonEmpty(raw.DataDir, defaultDataDir)
	slice := firstNonEmpty(raw.Resources.Slice, defaultSlice)

	var warnings []string
	var docker hostinfo.DockerInfo
	if dc, err := client.NewClientWithOpts(client.WithHost(dockerHost(raw)), client.WithAPIVersionNegotiation()); err == nil {
		docker = dockerInfo{dc}
	} else {
		warnings = append(warnings, fmt.Sprintf("docker client: %v", err))
	}

	probe := hostinfo.New(hostinfo.Options{DataDir: dataDir, Slice: slice, Docker: docker}, logger)
	facts, err := probe.Facts(ctx)
	if err != nil {
		// Partial facts are still useful; Resolve degrades to safe defaults.
		warnings = append(warnings, fmt.Sprintf("host probe: %v", err))
	}
	cfg, w, err := config.Resolve(raw, facts)
	if err != nil {
		return resolved{}, fmt.Errorf("resolve config: %w", err)
	}
	return resolved{cfg: cfg, facts: facts, warnings: append(warnings, w...), probe: probe}, nil
}

func dockerHost(c config.Config) string {
	return firstNonEmpty(c.Runner.DockerHost, "unix:///var/run/docker.sock")
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// dockerInfo adapts the docker client to hostinfo.DockerInfo.
type dockerInfo struct{ c *client.Client }

func (d dockerInfo) DockerInfo(ctx context.Context) ([]string, string, error) {
	info, err := d.c.Info(ctx)
	if err != nil {
		return nil, "", err
	}
	runtimes := make([]string, 0, len(info.Runtimes))
	for name := range info.Runtimes {
		runtimes = append(runtimes, name)
	}
	return runtimes, info.CgroupDriver, nil
}

// resolvedSummary is the stable JSON contract consumed by deploy scripts
// (deploy/scripts/render.sh). Add fields; never rename them.
type resolvedSummary struct {
	Slice        string `json:"slice"`
	CPUs         string `json:"cpus"`
	CPUCount     int    `json:"cpuCount"`
	CPUWeight    int    `json:"cpuWeight"`
	IOWeight     int    `json:"ioWeight"`
	MemoryBudget int64  `json:"memoryBudget"`
	MemoryMax    int64  `json:"memoryMax"`
	// MemorySafetyMargin, MemoryMaxCeiling and MemoryCeilingIntervalSeconds
	// are the elastic-ceiling settings above MemoryBudget (ADR-013).
	MemorySafetyMargin           int64   `json:"memorySafetyMargin"`
	MemoryMaxCeiling             int64   `json:"memoryMaxCeiling"`
	MemoryCeilingIntervalSeconds float64 `json:"memoryCeilingIntervalSeconds"`
	// MaxDeviceIOBusyPercent is the primary disk I/O admission gate
	// (ADR-015); MaxIOPressure (not otherwise in this summary) is its
	// host-wide PSI fallback when the device cannot be resolved.
	MaxDeviceIOBusyPercent float64 `json:"maxDeviceIOBusyPercent"`
	// SliceCgroupPath is Slice's path under /sys/fs/cgroup (nested slices
	// split on "-"), used by render.sh to grant ReadWritePaths for exactly
	// that one directory.
	SliceCgroupPath string   `json:"sliceCgroupPath"`
	MaxRunners      int      `json:"maxRunners"`
	DataDir         string   `json:"dataDir"`
	StateDB         string   `json:"stateDB"`
	Socket          string   `json:"socket"`
	MetricsAddr     string   `json:"metricsAddr"`
	Credentials     string   `json:"credentialsDir"`
	ReposDir        string   `json:"reposDir"`
	Image           string   `json:"image"`
	Runtime         string   `json:"runtime"`
	Network         string   `json:"network"`
	MirrorNetwork   string   `json:"mirrorNetwork"`
	RegistryMirror  string   `json:"registryMirror,omitempty"`
	NpmMirror       string   `json:"npmMirror,omitempty"`
	PipMirror       string   `json:"pipMirror,omitempty"`
	Quota           string   `json:"quota"`
	Profiles        []string `json:"profiles"`
	Warnings        []string `json:"warnings"`
	ConsoleAddr     string   `json:"consoleAddr"`    // "" = disabled
	ConsoleKey      string   `json:"consoleKeyFile"` // path, never the key
	Instance        string   `json:"instance"`
	// SharedImages* (ADR-019) are read directly from this summary by
	// render.sh, unlike packageCache's fields (not part of this summary):
	// the image list can't be hand-parsed out of YAML by the bash fallback
	// resolver the way packageCache's scalar fields are, so it is only
	// ever available once lanternd itself can be run to resolve it.
	SharedImagesEnabled                bool     `json:"sharedImagesEnabled"`
	SharedImagesImages                 []string `json:"sharedImagesImages"`
	SharedImagesMaxBytes               int64    `json:"sharedImagesMaxBytes"`
	SharedImagesRefreshIntervalSeconds float64  `json:"sharedImagesRefreshIntervalSeconds"`
	SharedImagesDir                    string   `json:"sharedImagesDir"`
}

func summarize(r resolved) resolvedSummary {
	c := r.cfg
	s := resolvedSummary{
		Slice: c.Resources.Slice, CPUs: c.Resources.CPUs, CPUCount: c.Resources.CPUCount,
		CPUWeight: c.Resources.CPUWeight, IOWeight: c.Resources.IOWeight,
		MemoryBudget: c.Resources.MemoryBudget, MemoryMax: c.Resources.MemoryMax,
		MemorySafetyMargin: c.Resources.MemorySafetyMargin, MemoryMaxCeiling: c.Resources.MemoryMaxCeiling,
		MemoryCeilingIntervalSeconds: c.Resources.MemoryCeilingInterval.Seconds(),
		MaxDeviceIOBusyPercent:       c.Resources.MaxDeviceIOBusyPercent,
		SliceCgroupPath:              hostinfo.SlicePath(c.Resources.Slice),
		MaxRunners:                   c.Resources.MaxRunners,
		DataDir:                      c.DataDir, StateDB: c.StateDB, Socket: c.Socket, MetricsAddr: c.MetricsAddr,
		Credentials: c.CredentialsDir, ReposDir: c.ReposDir,
		Image: c.Runner.Image, Runtime: c.Runner.Runtime, Network: c.Runner.Network,
		MirrorNetwork: c.Runner.MirrorNetwork, RegistryMirror: c.Runner.RegistryMirror,
		NpmMirror: c.Runner.NpmMirror, PipMirror: c.Runner.PipMirror,
		Quota: c.Disk.Quota, Warnings: r.warnings,
		ConsoleAddr: c.Console.Addr, ConsoleKey: c.Console.KeyFile,
		Instance:            c.Instance,
		SharedImagesEnabled: c.Cache.SharedImages.Enabled, SharedImagesMaxBytes: c.Cache.SharedImages.MaxBytes,
		SharedImagesRefreshIntervalSeconds: c.Cache.SharedImages.RefreshInterval.Seconds(),
		SharedImagesDir:                    c.Cache.SharedImages.Dir,
	}
	for name := range c.Profiles {
		s.Profiles = append(s.Profiles, name)
	}
	if s.Warnings == nil {
		s.Warnings = []string{}
	}
	s.SharedImagesImages = append([]string(nil), c.Cache.SharedImages.Images...)
	if s.SharedImagesImages == nil {
		s.SharedImagesImages = []string{}
	}
	return s
}

func printResolved(w io.Writer, r resolved, asJSON bool) error {
	s := summarize(r)
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(s)
	}
	rows := [][2]string{
		{"slice", s.Slice},
		{"cpus", fmt.Sprintf("%s (%d)", s.CPUs, s.CPUCount)},
		{"cpu weight", fmt.Sprint(s.CPUWeight)},
		{"memory budget (floor)", config.FormatBytes(s.MemoryBudget)},
		{"memory max", config.FormatBytes(s.MemoryMax)},
		{"elastic ceiling max", config.FormatBytes(s.MemoryMaxCeiling)},
		{"elastic safety margin", config.FormatBytes(s.MemorySafetyMargin)},
		{"max runners", fmt.Sprint(s.MaxRunners)},
		{"data dir", s.DataDir},
		{"socket", s.Socket},
		{"metrics", firstNonEmpty(s.MetricsAddr, "disabled")},
		{"console", firstNonEmpty(s.ConsoleAddr, "disabled")},
		{"image", s.Image},
		{"runtime", s.Runtime},
		{"quota", s.Quota},
		{"profiles", strings.Join(s.Profiles, ", ")},
	}
	for _, row := range rows {
		fmt.Fprintf(w, "%-14s %s\n", row[0]+":", row[1])
	}
	for _, warn := range s.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
	return nil
}
