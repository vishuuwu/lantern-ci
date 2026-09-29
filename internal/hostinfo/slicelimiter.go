package hostinfo

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// SliceLimiter writes live memory.high/memory.max into one cgroup v2 slice
// directory. It is the only place lanternd writes to cgroupfs, and it never
// writes anywhere but its own slice's directory.
type SliceLimiter struct {
	dir string // resolved cgroup directory for the slice, under root
	log *slog.Logger

	warnOnce sync.Once
}

// NewSliceLimiter returns a limiter for slice (e.g. "lantern.slice") rooted
// under root ("" = "/"; tests point it at a temp tree standing in for
// cgroupfs).
func NewSliceLimiter(root, slice string, logger *slog.Logger) *SliceLimiter {
	if root == "" {
		root = "/"
	}
	return &SliceLimiter{
		dir: filepath.Join(root, "/sys/fs/cgroup", SlicePath(slice)),
		log: logger,
	}
}

// SetLimits writes memory.high and memory.max, in bytes. A slice that does
// not exist yet (never started, or GC'd back out between jobs) returns
// ErrNoCgroup. Any other failure, typically a permission error when the unit
// was not granted write access to the slice's cgroup, is logged once and
// returned so the caller can fall back to the static floor instead of
// crashing.
func (l *SliceLimiter) SetLimits(high, max int64) error {
	if err := l.writeOne("memory.high", high); err != nil {
		return err
	}
	if err := l.writeOne("memory.max", max); err != nil {
		return err
	}
	return nil
}

func (l *SliceLimiter) writeOne(name string, v int64) error {
	path := filepath.Join(l.dir, name)
	// Defensive even though name is always one of the two constants above:
	// refuse to write anywhere but directly inside the slice directory.
	if filepath.Dir(path) != l.dir {
		return fmt.Errorf("slice limiter: refusing to write outside %s: %s", l.dir, path)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %w", path, ErrNoCgroup)
	}
	if err != nil {
		l.warn(path, err)
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	// cgroup v2 controller files expect the whole value in one write.
	if _, err := f.Write([]byte(formatLimit(v))); err != nil {
		l.warn(path, err)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (l *SliceLimiter) warn(path string, err error) {
	l.warnOnce.Do(func() {
		l.log.Warn("cannot adjust slice limits live; falling back to the static floor as the ceiling", "path", path, "err", err)
	})
}

// formatLimit renders bytes the way cgroup v2 memory.high/memory.max expect:
// a plain integer, or "max" for no limit.
func formatLimit(v int64) string {
	if v <= 0 {
		return "max"
	}
	return strconv.FormatInt(v, 10)
}
