package controller

import (
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

// SettingsFromConfig maps the resolved daemon config onto controller
// Settings. warnings are Resolve's warnings; they are reported by Status.
func SettingsFromConfig(r config.Resolved, host core.HostFacts, warnings []string, version string) Settings {
	return Settings{
		Profiles:     r.Profiles,
		DefaultImage: r.Runner.Image,
		ExtraEnv:     r.Runner.ExtraEnv,
		Defaults: RepoDefaults{
			Labels:            r.Defaults.Labels,
			MaxConcurrentJobs: r.Defaults.MaxConcurrentJobs,
			Profile:           r.Defaults.Profile,
			PreflightInterval: r.Defaults.PreflightInterval,
			WarmPoolMax:       r.Defaults.WarmPoolMax,
		},
		CacheEnabled:    r.Cache.Enabled,
		DataDir:         r.DataDir,
		Version:         version,
		StopGrace:       r.Runner.StopGrace,
		EvictAtPercent:  float64(r.Disk.EvictAtPercent),
		CacheGCInterval: r.Cache.GCInterval,
		Host:            host,
		Runtime:         r.Runner.Runtime,
		Warnings:        warnings,
		MemoryBudget:    r.Resources.MemoryBudget,
		MemoryMax:       r.Resources.MemoryMax,
	}
}
