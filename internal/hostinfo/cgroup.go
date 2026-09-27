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

// ContainerMemoryPeak reads a running container's memory.peak. The cgroup
// is removed when the container exits, so callers must sample it.
func (p *Probe) ContainerMemoryPeak(containerID string) (int64, error) {
	if containerID == "" || strings.ContainsAny(containerID, "/.") {
		return 0, fmt.Errorf("container memory peak: invalid container id %q", containerID)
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
	for _, c := range candidates {
		v, err := readCgroupInt(p.path(filepath.Join("/sys/fs/cgroup", c, "memory.peak")))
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
