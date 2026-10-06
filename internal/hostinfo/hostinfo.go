// Package hostinfo reads live host signals: memory, CPUs, pressure stall
// information, disk usage, cgroup v2 protections, mounts and docker runtime
// facts. Every file path is resolved under an injectable root so tests run
// against fake /proc and /sys trees.
package hostinfo

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fastcode/lantern/internal/core"
)

// DockerInfo reports what the docker daemon supports. The daemon wires in an
// adapter over the docker client so this package stays free of docker imports.
type DockerInfo interface {
	DockerInfo(ctx context.Context) (runtimes []string, cgroupDriver string, err error)
}

// Options configures a Probe.
type Options struct {
	// Root prefixes every host path ("" = "/"). Tests point it at a fake tree.
	Root string
	// DataDir is the host path whose filesystem Facts describes.
	DataDir string
	// Slice is lantern's own top-level slice, excluded from OtherMemoryMin.
	Slice string
	// Docker is optional; without it the docker facts stay empty.
	Docker DockerInfo
	// CPUCount overrides CPU discovery (default: this process's affinity mask).
	CPUCount func() (int, error)
	// Now overrides the clock DeviceIOBusyPercent uses to time samples
	// (default time.Now; tests point it at a fake clock).
	Now func() time.Time
}

// Probe implements core.HostProbe.
type Probe struct {
	root     string
	dataDir  string
	slice    string
	docker   DockerInfo
	cpuCount func() (int, error)
	now      func() time.Time
	log      *slog.Logger

	// devMu guards devSamples, the previous /proc/diskstats reading kept per
	// device so DeviceIOBusyPercent computes a delta against the last call
	// instead of blocking on two spaced-out reads.
	devMu      sync.Mutex
	devSamples map[string]diskstatsSample
}

var _ core.HostProbe = (*Probe)(nil)

// New returns a Probe. It does no I/O.
func New(opts Options, logger *slog.Logger) *Probe {
	p := &Probe{
		root:     opts.Root,
		dataDir:  opts.DataDir,
		slice:    opts.Slice,
		docker:   opts.Docker,
		cpuCount: opts.CPUCount,
		log:      logger,
	}
	if p.root == "" {
		p.root = "/"
	}
	if p.cpuCount == nil {
		p.cpuCount = affinityCPUCount
	}
	p.now = opts.Now
	if p.now == nil {
		p.now = time.Now
	}
	return p
}

// path maps a host path to its location under the probe root.
func (p *Probe) path(hostPath string) string {
	return filepath.Join(p.root, hostPath)
}

// Facts discovers static host facts. Memory and CPU count are required and
// fail the call; everything else degrades to its zero value with a warning
// log, because Resolve turns missing facts into operator-visible warnings.
func (p *Probe) Facts(ctx context.Context) (core.HostFacts, error) {
	var f core.HostFacts
	var err error
	if f.MemTotal, err = p.memTotal(); err != nil {
		return core.HostFacts{}, err
	}
	if f.NumCPU, err = p.cpuCount(); err != nil {
		return core.HostFacts{}, fmt.Errorf("count CPUs: %w", err)
	}

	if b, err := os.ReadFile(p.path("/proc/sys/kernel/osrelease")); err == nil {
		f.KernelVersion = strings.TrimSpace(string(b))
	} else {
		p.log.Warn("read kernel version", "err", err)
	}

	f.CgroupV2 = p.cgroupV2()
	if f.CgroupV2 {
		if f.OtherMemoryMin, err = p.OtherMemoryMin(); err != nil {
			p.log.Warn("read memory.min of other slices", "err", err)
		}
	}

	if p.dataDir != "" {
		if m, err := p.MountFor(p.dataDir); err == nil {
			f.DataDirFS = m.FSType
			f.XFSProjectQuota = m.XFSProjectQuota()
		} else {
			p.log.Warn("find data dir mount", "path", p.dataDir, "err", err)
		}
		if st, err := p.statfs(existingAncestor(p.path(p.dataDir))); err == nil {
			f.DataDirBytes = int64(st.Blocks) * int64(st.Bsize)
		} else {
			p.log.Warn("statfs data dir", "path", p.dataDir, "err", err)
		}
	}

	if p.docker != nil {
		runtimes, driver, err := p.docker.DockerInfo(ctx)
		if err != nil {
			p.log.Warn("query docker info", "err", err)
		} else {
			f.DockerRuntimes = runtimes
			f.SystemdCgroup = driver == "systemd"
		}
	}
	return f, nil
}

func (p *Probe) memTotal() (int64, error) {
	f, err := os.Open(p.path("/proc/meminfo"))
	if err != nil {
		return 0, fmt.Errorf("read meminfo: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// "MemTotal:       32653016 kB"
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse meminfo MemTotal %q: %w", fields[1], err)
			}
			return kb * 1024, nil
		}
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("read meminfo: %w", err)
	}
	return 0, errors.New("meminfo has no MemTotal")
}

// MemAvailable reads /proc/meminfo's MemAvailable estimate: the memory that
// can be given to a new workload without swapping, including reclaimable
// caches. The elastic memory ceiling is computed from it.
func (p *Probe) MemAvailable() (int64, error) {
	f, err := os.Open(p.path("/proc/meminfo"))
	if err != nil {
		return 0, fmt.Errorf("read meminfo: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse meminfo MemAvailable %q: %w", fields[1], err)
			}
			return kb * 1024, nil
		}
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("read meminfo: %w", err)
	}
	return 0, errors.New("meminfo has no MemAvailable")
}

func affinityCPUCount() (int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return 0, fmt.Errorf("sched_getaffinity: %w", err)
	}
	return set.Count(), nil
}

func (p *Probe) cgroupV2() bool {
	_, err := os.Stat(p.path("/sys/fs/cgroup/cgroup.controllers"))
	return err == nil
}

// OtherMemoryMin sums the memory protection promised to every top-level
// cgroup except lantern's slice. systemd writes MemoryMin= on the unit's own
// cgroup (often a service inside system.slice), so each subtree counts the
// larger of its own memory.min and the sum of its children's.
func (p *Probe) OtherMemoryMin() (int64, error) {
	root := p.path("/sys/fs/cgroup")
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, fmt.Errorf("list cgroups: %w", err)
	}
	var total int64
	for _, e := range entries {
		if !e.IsDir() || (p.slice != "" && e.Name() == p.slice) {
			continue
		}
		total += p.subtreeMemoryMin(filepath.Join(root, e.Name()))
	}
	return total, nil
}

func (p *Probe) subtreeMemoryMin(dir string) int64 {
	own := p.readMemoryMin(dir)
	var children int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		return own
	}
	for _, e := range entries {
		if e.IsDir() {
			children += p.subtreeMemoryMin(filepath.Join(dir, e.Name()))
		}
	}
	return max(own, children)
}

func (p *Probe) readMemoryMin(dir string) int64 {
	b, err := os.ReadFile(filepath.Join(dir, "memory.min"))
	if err != nil {
		return 0 // memory controller not enabled for this cgroup
	}
	s := strings.TrimSpace(string(b))
	if s == "max" {
		// "Protect everything" cannot be budgeted around; ignore it rather
		// than leave CI no memory at all.
		p.log.Warn("cgroup has memory.min=max; ignoring it for the CI budget", "cgroup", dir)
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		p.log.Warn("parse memory.min", "cgroup", dir, "value", s)
		return 0
	}
	return v
}

// PSI returns the avg10 "some" percentages for cpu, memory and io. It fails
// when the kernel has no PSI support (CONFIG_PSI off or psi=0).
func (p *Probe) PSI() (core.PSI, error) {
	var out core.PSI
	for _, r := range []struct {
		name string
		dst  *float64
	}{{"cpu", &out.CPU}, {"memory", &out.Memory}, {"io", &out.IO}} {
		v, err := p.readPSI(r.name)
		if err != nil {
			return core.PSI{}, err
		}
		*r.dst = v
	}
	return out, nil
}

func (p *Probe) readPSI(resource string) (float64, error) {
	b, err := os.ReadFile(p.path("/proc/pressure/" + resource))
	if err != nil {
		return 0, fmt.Errorf("read %s pressure: %w", resource, err)
	}
	return parseSomePressure(b, resource, "avg10")
}

// parseSomePressure extracts one "some" window (avg10, avg60, avg300) from a
// pressure file: "some avg10=1.23 avg60=0.50 avg300=0.10 total=12345".
func parseSomePressure(b []byte, resource, window string) (float64, error) {
	for line := range strings.Lines(string(b)) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "some" {
			continue
		}
		for _, kv := range fields[1:] {
			if v, ok := strings.CutPrefix(kv, window+"="); ok {
				f, err := strconv.ParseFloat(v, 64)
				if err != nil {
					return 0, fmt.Errorf("parse %s pressure %q: %w", resource, kv, err)
				}
				return f, nil
			}
		}
	}
	return 0, fmt.Errorf("%s pressure: no \"some %s\" field", resource, window)
}

// Disk reports usage of the filesystem holding path the way df does: used
// percent excludes blocks reserved for root.
func (p *Probe) Disk(path string) (usedPct float64, freeBytes int64, inodesFreePct float64, err error) {
	st, err := p.statfs(p.path(path))
	if err != nil {
		return 0, 0, 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	used := st.Blocks - st.Bfree
	if denom := used + st.Bavail; denom > 0 {
		usedPct = float64(used) / float64(denom) * 100
	}
	freeBytes = int64(st.Bavail) * int64(st.Bsize)
	inodesFreePct = 100 // filesystems such as btrfs report no inode limit
	if st.Files > 0 {
		inodesFreePct = float64(st.Ffree) / float64(st.Files) * 100
	}
	return usedPct, freeBytes, inodesFreePct, nil
}

func (p *Probe) statfs(path string) (unix.Statfs_t, error) {
	var st unix.Statfs_t
	err := unix.Statfs(path, &st)
	return st, err
}

// existingAncestor returns path or its nearest existing parent, so the data
// volume can be sized before the data dir itself is created.
func existingAncestor(path string) string {
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}
