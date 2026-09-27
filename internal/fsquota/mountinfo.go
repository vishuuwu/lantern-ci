package fsquota

import (
	"bufio"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
)

// mountInfo is one parsed line of /proc/self/mountinfo (see proc(5)).
type mountInfo struct {
	MountPoint   string
	FSType       string
	Source       string
	MountOptions []string
	SuperOptions []string
}

// hasOption reports whether opt appears in either the per-mount or the
// superblock options. XFS reports quota flags in the superblock options.
func (m mountInfo) hasOption(opt string) bool {
	for _, o := range m.MountOptions {
		if o == opt {
			return true
		}
	}
	for _, o := range m.SuperOptions {
		if o == opt {
			return true
		}
	}
	return false
}

// projectQuotaEnforced reports whether the mount is XFS with project quota
// accounting and enforcement on. "pqnoenforce" accounts but does not limit,
// which is not good enough to fence jobs, so it does not count.
func (m mountInfo) projectQuotaEnforced() bool {
	return m.FSType == "xfs" && (m.hasOption("prjquota") || m.hasOption("pquota"))
}

func parseMountInfo(r io.Reader) ([]mountInfo, error) {
	var mounts []mountInfo
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		m, err := parseMountInfoLine(line)
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, m)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	return mounts, nil
}

// parseMountInfoLine parses:
//
//	36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue
//
// The number of optional fields before "-" varies.
func parseMountInfoLine(line string) (mountInfo, error) {
	fields := strings.Fields(line)
	sep := -1
	for i := 6; i < len(fields); i++ {
		if fields[i] == "-" {
			sep = i
			break
		}
	}
	if len(fields) < 6 || sep < 0 || len(fields) < sep+3 {
		return mountInfo{}, fmt.Errorf("malformed mountinfo line %q", line)
	}
	m := mountInfo{
		MountPoint:   unescapeMountField(fields[4]),
		MountOptions: strings.Split(fields[5], ","),
		FSType:       fields[sep+1],
		Source:       unescapeMountField(fields[sep+2]),
	}
	if len(fields) > sep+3 {
		m.SuperOptions = strings.Split(fields[sep+3], ",")
	}
	return m, nil
}

// unescapeMountField decodes the octal escapes (\040 for space, etc.) the
// kernel uses for whitespace and backslashes in mountinfo paths.
func unescapeMountField(s string) string {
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

// mountFor returns the mount that contains path: the longest mount point that
// is a prefix of path. Later entries win for equal mount points because they
// are stacked on top of earlier ones. path must be absolute and clean.
func mountFor(mounts []mountInfo, path string) (mountInfo, bool) {
	best, found := mountInfo{}, false
	for _, m := range mounts {
		if !pathWithin(path, m.MountPoint) {
			continue
		}
		if !found || len(m.MountPoint) >= len(best.MountPoint) {
			best, found = m, true
		}
	}
	return best, found
}

// pathWithin reports whether path equals dir or lies beneath it.
func pathWithin(path, dir string) bool {
	if dir == "/" {
		return filepath.IsAbs(path)
	}
	return path == dir || strings.HasPrefix(path, dir+"/")
}
