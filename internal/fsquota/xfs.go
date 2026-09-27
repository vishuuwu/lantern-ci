// Package fsquota enforces per-directory disk limits for job and cache
// directories.
//
// On XFS mounted with project quotas (prjquota/pquota) each directory gets its
// own project ID with PROJINHERIT, and a hard block limit set via quotactl(2).
// Everything is done with syscalls (FS_IOC_FSSETXATTR and Q_XSETQLIM); no
// xfs_quota binary or /etc/projects entries are needed. On any other
// filesystem Detect returns Noop, which enforces nothing but still measures.
package fsquota

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fastcode/lantern/internal/core"
)

const mountInfoPath = "/proc/self/mountinfo"

// XFS implements core.Quota with XFS project quotas. Paths passed to it must
// be directories strictly beneath its root, on the same filesystem.
type XFS struct {
	root   string   // symlink-resolved root, used for the mount lookup
	roots  []string // root as configured and as resolved; paths may use either
	ops    projectOps
	logger *slog.Logger

	mu  sync.Mutex
	ids *idMap
}

var _ core.Quota = (*XFS)(nil)

// NewXFS returns a Quota for directories under root. It fails if root is not
// on an XFS filesystem mounted with project quota enforcement. Setting limits
// requires CAP_SYS_ADMIN; that is checked lazily on first use.
func NewXFS(root string, logger *slog.Logger) (*XFS, error) {
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return nil, fmt.Errorf("xfs quota: %w", err)
	}
	defer f.Close()
	mounts, err := parseMountInfo(f)
	if err != nil {
		return nil, fmt.Errorf("xfs quota: %w", err)
	}
	return newXFS(root, mounts, nil, logger)
}

// newXFS resolves root against mounts. ops == nil selects the real syscalls.
func newXFS(root string, mounts []mountInfo, ops projectOps, logger *slog.Logger) (*XFS, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	given, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("xfs quota: %w", err)
	}
	// Resolve symlinks so the mount lookup sees the real location.
	abs, err := filepath.EvalSymlinks(given)
	if err != nil {
		return nil, fmt.Errorf("xfs quota: resolve root: %w", err)
	}
	m, ok := mountFor(mounts, abs)
	if !ok {
		return nil, fmt.Errorf("xfs quota: no mount found for %s", abs)
	}
	if m.FSType != "xfs" {
		return nil, fmt.Errorf("xfs quota: %s is on %s (%s), not xfs", abs, m.MountPoint, m.FSType)
	}
	if !m.projectQuotaEnforced() {
		return nil, fmt.Errorf("xfs quota: %s is not mounted with prjquota; add it to the mount options in /etc/fstab and remount", m.MountPoint)
	}
	if ops == nil {
		if !filepath.IsAbs(m.Source) {
			return nil, fmt.Errorf("xfs quota: mount %s has no block device source (%q)", m.MountPoint, m.Source)
		}
		ops = sysOps{device: m.Source}
	}
	ids, err := loadIDMap(filepath.Join(abs, idMapFile))
	if err != nil {
		return nil, fmt.Errorf("xfs quota: %w", err)
	}
	roots := []string{abs}
	if given != abs {
		roots = append(roots, given)
	}
	return &XFS{root: abs, roots: roots, ops: ops, logger: logger, ids: ids}, nil
}

func (q *XFS) Supported() bool { return true }

// Set limits path (and everything created under it later) to bytes.
// Calling it again for the same path updates the limit.
func (q *XFS) Set(path string, bytes int64) error {
	if bytes <= 0 {
		return fmt.Errorf("set quota on %s: limit must be positive, got %d", path, bytes)
	}
	abs, rel, err := q.rel(path)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	_, existed := q.ids.lookup(rel)
	id, err := q.ids.assign(rel, func(id uint32) (bool, error) {
		b, n, err := q.ops.Usage(id)
		return b > 0 || n > 0, err
	})
	if err != nil {
		return fmt.Errorf("set quota on %s: %w", abs, err)
	}
	undo := func() {
		if !existed {
			q.ids.release(rel)
		}
	}
	if err := q.ids.save(); err != nil {
		undo()
		return fmt.Errorf("set quota on %s: %w", abs, err)
	}
	if err := q.ops.SetProjectTree(abs, id, true); err != nil {
		undo()
		q.saveLogged()
		return fmt.Errorf("set quota on %s: %w", abs, err)
	}
	if err := q.ops.SetLimit(id, bytes); err != nil {
		undo()
		q.saveLogged()
		return fmt.Errorf("set quota on %s: %w", abs, err)
	}
	q.logger.Debug("quota set", "path", abs, "project", id, "bytes", bytes)
	return nil
}

// Clear removes path's limit and frees its project ID. If path still exists
// its files are moved back to project 0 so a later owner of the ID does not
// inherit their usage; clearing after deletion avoids that walk.
func (q *XFS) Clear(path string) error {
	abs, rel, err := q.rel(path)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	id, ok := q.ids.lookup(rel)
	if !ok {
		return nil
	}
	if err := q.ops.SetLimit(id, 0); err != nil {
		return fmt.Errorf("clear quota on %s: %w", abs, err)
	}
	if _, err := os.Lstat(abs); err == nil {
		if err := q.ops.SetProjectTree(abs, 0, false); err != nil {
			return fmt.Errorf("clear quota on %s: %w", abs, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("clear quota on %s: %w", abs, err)
	}
	q.ids.release(rel)
	if err := q.ids.save(); err != nil {
		return fmt.Errorf("clear quota on %s: %w", abs, err)
	}
	return nil
}

// Usage reports bytes charged to path's project, which is exact and O(1). For
// directories without a quota it falls back to walking the tree.
func (q *XFS) Usage(path string) (int64, error) {
	abs, rel, err := q.rel(path)
	if err != nil {
		return 0, err
	}
	q.mu.Lock()
	id, ok := q.ids.lookup(rel)
	q.mu.Unlock()
	if !ok {
		return diskUsage(abs)
	}
	b, _, err := q.ops.Usage(id)
	if err != nil {
		return 0, fmt.Errorf("quota usage of %s: %w", abs, err)
	}
	return b, nil
}

func (q *XFS) saveLogged() {
	if err := q.ids.save(); err != nil {
		q.logger.Warn("persist project id map", "err", err)
	}
}

// rel validates that path is strictly beneath the quota root and returns its
// absolute form and the map key. Symlinks are not resolved: callers hand us
// directories they created, and resolving would let a link redirect a quota.
func (q *XFS) rel(path string) (abs, rel string, err error) {
	abs, err = filepath.Abs(path)
	if err != nil {
		return "", "", fmt.Errorf("quota path %q: %w", path, err)
	}
	for _, root := range q.roots {
		if pathWithin(abs, root) && abs != root {
			return abs, strings.TrimPrefix(abs[len(root):], "/"), nil
		}
	}
	return "", "", fmt.Errorf("quota path %s is not beneath quota root %s", abs, q.root)
}

// Detect returns an XFS quota for root when its filesystem supports project
// quotas, and Noop otherwise (logging why, so operators can fix the mount).
func Detect(root string, logger *slog.Logger) core.Quota {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	q, err := NewXFS(root, logger)
	if err != nil {
		logger.Warn("disk quotas unavailable; per-job disk limits will not be enforced", "root", root, "reason", err)
		return NewNoop()
	}
	logger.Info("disk quotas enabled", "root", q.root, "type", "xfs-project")
	return q
}
