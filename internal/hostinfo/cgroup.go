package hostinfo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrNoCgroup: no such cgroup or file (not set up, gone, or kernel < 5.19).
var ErrNoCgroup = errors.New("cgroup not found")

// SlicePath maps a slice unit to its cgroup dir: "a-b.slice" is in "a.slice".
func SlicePath(slice string) string {
	name, ok := strings.CutSuffix(slice, ".slice")
	if !ok || name == "" || name == "-" {
		return slice
	}
	parts := strings.Split(name, "-")
	dirs := make([]string, 0, len(parts))
	for i := range parts {
		dirs = append(dirs, strings.Join(parts[:i+1], "-")+".slice")
	}
	return filepath.Join(dirs...)
}

// SliceMemoryUsage is the slice's working set: memory.current minus
// inactive_file, since reclaimable page cache would otherwise block admission.
func (p *Probe) SliceMemoryUsage() (int64, error) {
	if p.slice == "" {
		return 0, fmt.Errorf("slice memory usage: no slice configured: %w", ErrNoCgroup)
	}
	dir := p.path(filepath.Join("/sys/fs/cgroup", SlicePath(p.slice)))
	current, err := readCgroupInt(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, fmt.Errorf("slice %s memory usage: %w", p.slice, err)
	}
	if inactive, err := readStatField(filepath.Join(dir, "memory.stat"), "inactive_file"); err == nil {
		current = max(current-inactive, 0)
	}
	return current, nil
}

// SliceIOPressure is the slice's own avg60 "some" IO pressure (io.pressure
// in its cgroup). Unlike host-wide /proc/pressure/io it counts only tasks in
// the slice, so a neighbor's network-mount waits cannot trip it (ADR-016).
func (p *Probe) SliceIOPressure() (float64, error) {
	if p.slice == "" {
		return 0, fmt.Errorf("slice io pressure: no slice configured: %w", ErrNoCgroup)
	}
	b, err := os.ReadFile(p.path(filepath.Join("/sys/fs/cgroup", SlicePath(p.slice), "io.pressure")))
	if err != nil {
		return 0, fmt.Errorf("slice %s io pressure: %w", p.slice, err)
	}
	return parseSomePressure(b, "slice "+p.slice+" io", "avg60")
}

// ContainerMemoryPeak reads a running container's memory.peak. The cgroup
// is removed when the container exits, so callers must sample it.
func (p *Probe) ContainerMemoryPeak(containerID string) (int64, error) {
	dirs, err := p.containerCgroupDirs(containerID)
	if err != nil {
		return 0, fmt.Errorf("container memory peak: %w", err)
	}
	for _, dir := range dirs {
		v, err := readCgroupInt(filepath.Join(dir, "memory.peak"))
		if errors.Is(err, ErrNoCgroup) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("container %.12s memory peak: %w", containerID, err)
		}
		return v, nil
	}
	return 0, fmt.Errorf("container %.12s memory peak: %w", containerID, ErrNoCgroup)
}

// ContainerMemoryUsage samples a running container's memory.peak (0 on
// kernels without it) and its resident memory: what memory.stat says cannot
// be reclaimed (see ResidentMemory). Page cache, which docker builds fill up
// to the limit, is not resident.
func (p *Probe) ContainerMemoryUsage(containerID string) (peak, resident int64, err error) {
	dirs, err := p.containerCgroupDirs(containerID)
	if err != nil {
		return 0, 0, fmt.Errorf("container memory usage: %w", err)
	}
	for _, dir := range dirs {
		b, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, 0, fmt.Errorf("container %.12s memory usage: %w", containerID, err)
		}
		resident, err = ResidentMemory(b)
		if err != nil {
			return 0, 0, fmt.Errorf("container %.12s memory usage: %w", containerID, err)
		}
		peak, err = readCgroupInt(filepath.Join(dir, "memory.peak"))
		if err != nil && !errors.Is(err, ErrNoCgroup) {
			return 0, 0, fmt.Errorf("container %.12s memory usage: %w", containerID, err)
		}
		return peak, resident, nil
	}
	return 0, 0, fmt.Errorf("container %.12s memory usage: %w", containerID, ErrNoCgroup)
}

// ResidentMemory is anon + shmem + kernel from a cgroup v2 memory.stat.
// Kernels before 5.18 have no "kernel" field; its main parts are summed then.
func ResidentMemory(stat []byte) (int64, error) {
	fields := map[string]int64{}
	for line := range strings.Lines(string(stat)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		switch k {
		case "anon", "shmem", "kernel", "kernel_stack", "slab_unreclaimable", "pagetables", "sock":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("memory.stat %s %q: %w", k, v, err)
			}
			fields[k] = n
		}
	}
	if _, ok := fields["anon"]; !ok {
		return 0, errors.New("memory.stat: no anon field")
	}
	kernel, ok := fields["kernel"]
	if !ok {
		kernel = fields["kernel_stack"] + fields["slab_unreclaimable"] + fields["pagetables"] + fields["sock"]
	}
	return fields["anon"] + fields["shmem"] + kernel, nil
}

func (p *Probe) containerCgroupDirs(containerID string) ([]string, error) {
	if containerID == "" || strings.ContainsAny(containerID, "/.") {
		return nil, fmt.Errorf("invalid container id %q", containerID)
	}
	var candidates []string
	if p.slice != "" {
		candidates = append(candidates,
			filepath.Join(SlicePath(p.slice), "docker-"+containerID+".scope"),
			filepath.Join(SlicePath(p.slice), containerID))
	}
	candidates = append(candidates,
		filepath.Join("system.slice", "docker-"+containerID+".scope"),
		filepath.Join("docker", containerID))
	for i, c := range candidates {
		candidates[i] = p.path(filepath.Join("/sys/fs/cgroup", c))
	}
	return candidates, nil
}

func readCgroupInt(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("%s: %w", path, ErrNoCgroup)
	}
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(b))
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s %q: %w", path, s, err)
	}
	return v, nil
}

func readStatField(path, key string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(b)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && k == key {
			return strconv.ParseInt(v, 10, 64)
		}
	}
	return 0, fmt.Errorf("%s: no %s field", path, key)
}
