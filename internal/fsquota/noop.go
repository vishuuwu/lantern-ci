package fsquota

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/fastcode/lantern/internal/core"
)

// Noop is the Quota used when the data directory cannot enforce limits. Set
// and Clear do nothing so callers can apply quotas unconditionally; Usage
// still reports real allocation by walking the tree.
type Noop struct{}

var _ core.Quota = Noop{}

// NewNoop returns a Quota that enforces nothing.
func NewNoop() Noop { return Noop{} }

func (Noop) Supported() bool                    { return false }
func (Noop) Set(path string, bytes int64) error { return nil }
func (Noop) Clear(path string) error            { return nil }

// Usage returns the bytes allocated under path.
func (Noop) Usage(path string) (int64, error) { return diskUsage(path) }

// diskUsage sums allocated blocks (not apparent sizes, so sparse files and
// preallocation are accounted like the kernel does) under root. It stays on
// root's filesystem, counts each hard-linked inode once, and tolerates files
// disappearing mid-walk because job directories change while we look.
func diskUsage(root string) (int64, error) {
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return 0, fmt.Errorf("disk usage of %s: %w", root, err)
	}
	rootStat, ok := rootInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("disk usage of %s: no stat data", root)
	}

	type inode struct{ dev, ino uint64 }
	seen := map[inode]struct{}{}
	var total int64

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if d.IsDir() && uint64(st.Dev) != uint64(rootStat.Dev) {
			return fs.SkipDir
		}
		if !d.IsDir() && st.Nlink > 1 {
			key := inode{uint64(st.Dev), uint64(st.Ino)}
			if _, dup := seen[key]; dup {
				return nil
			}
			seen[key] = struct{}{}
		}
		// st_blocks is always in 512-byte units regardless of fs block size.
		total += int64(st.Blocks) * 512
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("disk usage of %s: %w", root, err)
	}
	return total, nil
}
