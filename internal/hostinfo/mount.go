package hostinfo

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Mount is one /proc/self/mountinfo entry.
type Mount struct {
	MountPoint   string
	FSType       string
	Source       string
	Options      []string // per-mount options (rw, relatime, ...)
	SuperOptions []string // filesystem options (prjquota, ...)
}

// XFSProjectQuota reports whether project quotas are enforced on this mount.
// pqnoenforce (accounting only) does not count: it cannot stop a job.
func (m Mount) XFSProjectQuota() bool {
	if m.FSType != "xfs" {
		return false
	}
	return slices.ContainsFunc(m.SuperOptions, func(o string) bool {
		return o == "prjquota" || o == "pquota"
	})
}

// MountFor returns the mount holding hostPath: the entry with the longest
// mount point that is a path prefix of it (the last one wins on ties, since
// later mounts shadow earlier ones). Symlinks are resolved when the path exists.
func (p *Probe) MountFor(hostPath string) (Mount, error) {
	target := filepath.Clean(hostPath)
	real, err1 := filepath.EvalSymlinks(p.path(target))
	root, err2 := filepath.EvalSymlinks(p.root)
	if err1 == nil && err2 == nil {
		if rel, err := filepath.Rel(root, real); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			target = filepath.Join("/", rel)
		}
	}
	mounts, err := p.mounts()
	if err != nil {
		return Mount{}, err
	}
	best := -1
	for i, m := range mounts {
		if !underMount(target, m.MountPoint) {
			continue
		}
		if best < 0 || len(m.MountPoint) >= len(mounts[best].MountPoint) {
			best = i
		}
	}
	if best < 0 {
		return Mount{}, fmt.Errorf("no mount contains %s", hostPath)
	}
	return mounts[best], nil
}

func underMount(path, mountPoint string) bool {
	return mountPoint == "/" || path == mountPoint || strings.HasPrefix(path, mountPoint+"/")
}

func (p *Probe) mounts() ([]Mount, error) {
	f, err := os.Open(p.path("/proc/self/mountinfo"))
	if err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	defer f.Close()
	var out []Mount
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		m, ok := parseMountInfoLine(sc.Text())
		if ok {
			out = append(out, m)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	return out, nil
}

// parseMountInfoLine parses one line of proc(5) mountinfo:
//
//	36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue
//
// Fields 7.. are optional tags terminated by a lone "-".
func parseMountInfoLine(line string) (Mount, bool) {
	fields := strings.Fields(line)
	sep := slices.Index(fields, "-")
	if sep < 6 || len(fields) < sep+3 {
		return Mount{}, false
	}
	m := Mount{
		MountPoint: unescapeOctal(fields[4]),
		Options:    strings.Split(fields[5], ","),
		FSType:     fields[sep+1],
		Source:     unescapeOctal(fields[sep+2]),
	}
	if len(fields) > sep+3 {
		m.SuperOptions = strings.Split(fields[sep+3], ",")
	}
	return m, true
}

// unescapeOctal decodes the \NNN escapes the kernel uses for space, tab,
// newline and backslash in mountinfo paths.
func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
