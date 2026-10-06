package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

// Load reads a lantern.yaml file. Unknown fields are rejected so typos do not
// silently fall back to defaults. The result is validated but not resolved.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates YAML (or JSON) configuration bytes.
func Parse(data []byte) (Config, error) {
	var cfg Config
	if err := yaml.UnmarshalStrict(data, &cfg); err != nil {
		return Config{}, cleanDecodeError(err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// cleanDecodeError strips the layered prefixes sigs.k8s.io/yaml adds so the
// operator sees e.g. `json: unknown field "memoryBudgt"` directly.
func cleanDecodeError(err error) error {
	msg := err.Error()
	for _, p := range []string{"error unmarshaling JSON: ", "while decoding JSON: "} {
		msg = strings.TrimPrefix(msg, p)
	}
	return errors.New(msg)
}

var (
	validRuntimes  = []string{"", "auto", "sysbox", "privileged", "none"}
	validQuotas    = []string{"", "auto", "xfs", "none"}
	validLogLevels = []string{"", "debug", "info", "warn", "error"}
)

// Validate performs the checks that need no host facts: syntax of sizes,
// cpusets and enums, and value ranges. All problems are reported together.
// maxSocketPathLen is the longest unix socket path Linux accepts: sun_path
// holds 108 bytes including the terminating NUL. Longer paths fail at
// listen time with a bare "invalid argument".
const maxSocketPathLen = 107

var instancePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (c Config) Validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	for _, f := range []struct{ name, path string }{
		{"dataDir", c.DataDir}, {"stateDB", c.StateDB}, {"socket", c.Socket},
		{"credentialsDir", c.CredentialsDir}, {"reposDir", c.ReposDir},
		{"alerts.slackWebhookFile", c.Alerts.SlackWebhookFile},
		{"console.keyFile", c.Console.KeyFile},
	} {
		if f.path != "" && !filepath.IsAbs(f.path) {
			fail("%s: %q must be an absolute path", f.name, f.path)
		}
	}
	if c.Instance != "" && !instancePattern.MatchString(c.Instance) {
		fail("instance: %q must be a lowercase DNS label (a-z, 0-9, -)", c.Instance)
	}
	if n := len(c.Socket); n > maxSocketPathLen {
		fail("socket path is %d bytes; unix sockets allow at most %d — use a shorter path such as %s",
			n, maxSocketPathLen, DefaultSocket)
	}
	size := func(field, v string) {
		if v == "" {
			return
		}
		if _, err := ParseBytes(v); err != nil {
			fail("%s: %w", field, err)
		}
	}
	intRange := func(field string, v, lo, hi int) {
		if v != 0 && (v < lo || v > hi) {
			fail("%s: %d out of range [%d, %d]", field, v, lo, hi)
		}
	}
	nonNeg := func(field string, d Duration) {
		if d.Duration < 0 {
			fail("%s: must not be negative", field)
		}
	}
	oneOf := func(field, v string, allowed []string) {
		for _, a := range allowed {
			if v == a {
				return
			}
		}
		fail("%s: %q is not one of %s", field, v, strings.Join(allowed[1:], ", "))
	}

	r := c.Resources
	if r.CPUs != "" {
		if _, err := ParseCPUSet(r.CPUs); err != nil {
			fail("resources.cpus: %w", err)
		}
	}
	if r.ReservedCPUs < 0 {
		fail("resources.reservedCPUs: must not be negative")
	}
	intRange("resources.cpuWeight", r.CPUWeight, 1, 10000)
	intRange("resources.ioWeight", r.IOWeight, 1, 10000)
	intRange("resources.oomScoreAdj", r.OOMScoreAdj, -1000, 1000)
	size("resources.memoryBudget", r.MemoryBudget)
	size("resources.memoryMax", r.MemoryMax)
	size("resources.memorySafetyMargin", r.MemorySafetyMargin)
	size("resources.memoryMaxCeiling", r.MemoryMaxCeiling)
	nonNeg("resources.memoryCeilingInterval", r.MemoryCeilingInterval)
	for _, f := range []struct {
		name string
		v    float64
	}{
		{"resources.maxMemoryPressure", r.MaxMemoryPressure},
		{"resources.maxIOPressure", r.MaxIOPressure},
		{"resources.maxCPUPressure", r.MaxCPUPressure},
		{"resources.maxSliceIOPressure", r.MaxSliceIOPressure},
	} {
		if f.v > 100 {
			fail("%s: %g exceeds 100 (PSI is a percentage)", f.name, f.v)
		}
	}
	if r.MaxRunners < 0 {
		fail("resources.maxRunners: must not be negative")
	}

	d := c.Disk
	intRange("disk.evictAtPercent", d.EvictAtPercent, 1, 100)
	intRange("disk.stopAtPercent", d.StopAtPercent, 1, 100)
	intRange("disk.minFreeInodesPercent", d.MinFreeInodesPercent, 1, 99)
	if evict, stop := orInt(d.EvictAtPercent, defaultEvictAtPercent), orInt(d.StopAtPercent, defaultStopAtPercent); evict >= stop {
		fail("disk: evictAtPercent (%d) must be below stopAtPercent (%d) so eviction runs before admission stops", evict, stop)
	}
	size("disk.minFree", d.MinFree)
	oneOf("disk.quota", d.Quota, validQuotas)

	oneOf("runner.runtime", c.Runner.Runtime, validRuntimes)
	nonNeg("runner.maxJobDuration", c.Runner.MaxJobDuration)
	nonNeg("runner.idleTimeout", c.Runner.IdleTimeout)
	nonNeg("runner.stopGrace", c.Runner.StopGrace)
	for k := range c.Runner.ExtraEnv {
		if k == "" || strings.ContainsAny(k, "= \t\n") {
			fail("runner.extraEnv: invalid variable name %q", k)
		}
	}

	if c.Cache.MaxLeasesPerRepo < 0 {
		fail("cache.maxLeasesPerRepo: must not be negative")
	}
	size("cache.maxBytesPerRepo", c.Cache.MaxBytesPerRepo)
	size("cache.maxTotalBytes", c.Cache.MaxTotalBytes)
	nonNeg("cache.ttl", c.Cache.TTL)
	nonNeg("cache.gcInterval", c.Cache.GCInterval)

	size("cache.sharedImages.maxBytes", c.Cache.SharedImages.MaxBytes)
	nonNeg("cache.sharedImages.refreshInterval", c.Cache.SharedImages.RefreshInterval)
	for i, img := range c.Cache.SharedImages.Images {
		switch {
		case strings.TrimSpace(img) == "":
			fail("cache.sharedImages.images[%d]: empty image reference", i)
		case strings.ContainsAny(img, " \t\n"):
			fail("cache.sharedImages.images[%d]: %q must not contain whitespace", i, img)
		}
	}

	size("packageCache.maxBytes", c.PackageCache.MaxBytes)
	nonNeg("packageCache.pruneInterval", c.PackageCache.PruneInterval)

	for _, name := range slices.Sorted(maps.Keys(c.Profiles)) {
		p := c.Profiles[name]
		field := "profiles." + name
		if !validName(name) {
			fail("%s: profile names must be lowercase letters, digits and '-'", field)
		}
		size(field+".memoryReserve", p.MemoryReserve)
		size(field+".memoryLimit", p.MemoryLimit)
		size(field+".diskQuota", p.DiskQuota)
		size(field+".tmpfsSize", p.TmpfsSize)
		if p.CPULimit < 0 {
			fail("%s.cpuLimit: must not be negative", field)
		}
		if p.PidsLimit < 0 {
			fail("%s.pidsLimit: must not be negative", field)
		}
		nonNeg(field+".timeout", p.Timeout)
	}

	if c.Breaker.Threshold < 0 {
		fail("breaker.threshold: must not be negative")
	}
	for i, b := range c.Breaker.Backoff {
		if b.Duration <= 0 {
			fail("breaker.backoff[%d]: must be positive", i)
		}
	}
	nonNeg("alerts.minInterval", c.Alerts.MinInterval)

	if c.Defaults.MaxConcurrentJobs < 0 {
		fail("defaults.maxConcurrentJobs: must not be negative")
	}
	if c.Defaults.WarmPoolMax < 0 {
		fail("defaults.warmPoolMax: must not be negative")
	}
	nonNeg("defaults.preflightInterval", c.Defaults.PreflightInterval)
	for _, l := range c.Defaults.Labels {
		if strings.TrimSpace(l) == "" {
			fail("defaults.labels: empty label")
		}
	}
	oneOf("logLevel", c.LogLevel, validLogLevels)
	if a := c.Console.Addr; a != "" && a != "off" {
		if _, port, err := net.SplitHostPort(a); err != nil {
			fail("console.addr: %q must be host:port or \"off\": %v", a, err)
		} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			fail("console.addr: %q has an invalid port", a)
		}
	}

	return errors.Join(errs...)
}

func validName(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}
