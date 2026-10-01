package cache

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// diskUsage returns the bytes allocated under root, counting hard-linked
// files once. It stops early when ctx is cancelled.
func diskUsage(ctx context.Context, root string) (int64, error) {
	type inode struct{ dev, ino uint64 }
	seen := map[inode]struct{}{}
	var total int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // removed while walking; a job may be running
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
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
			total += info.Size()
			return nil
		}
		if st.Nlink > 1 && !d.IsDir() {
			k := inode{uint64(st.Dev), st.Ino}
			if _, dup := seen[k]; dup {
				return nil
			}
			seen[k] = struct{}{}
		}
		total += st.Blocks * 512
		return nil
	})
	return total, err
}

// seedSharedImages populates dockerDir (a freshly created lease's docker/
// subdirectory) from store, the shared, read-only pool of pre-pulled base
// image layers populated by the lantern-image-seed-populate maintenance job
// (cache.sharedImages, ADR-019).
//
// Only three subtrees are copied, covering both of dockerd's two on-disk
// layouts (verified by hand against the actual images/runner image, Docker
// 29.8.1, which defaults to the second one):
//   - classic overlay2 graphdriver: overlay2/ (layer contents) plus
//     image/overlay2/ (the image/layer db);
//   - containerd-snapshotter integration (images/runner's actual default):
//     everything -- content-addressable blobs, unpacked snapshots and the
//     image index alike -- lives under containerd/daemon/ instead, and
//     overlay2/ does not exist at all.
//
// Copying all three and skipping whichever don't exist works unmodified
// under either mode, present or future. The rest of a data-root
// (containers/, network/, volumes/, ...) is per-instance runtime state a
// lease must generate for itself regardless of storage mode.
//
// A missing store, or a missing subtree (not yet populated, or populated
// before this subtree existed), is not an error: whatever is present is
// copied and the lease is otherwise left exactly as it would be with
// sharing disabled, so a job always runs, just without the optimisation.
func seedSharedImages(store, dockerDir string) error {
	var errs []error
	for _, sub := range []string{"overlay2", "image", "containerd"} {
		src := filepath.Join(store, sub)
		if _, err := os.Lstat(src); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		if err := reflinkCopyTree(src, filepath.Join(dockerDir, sub)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reflinkCopyTree recursively copies src to dst, preserving directory modes
// and symlinks verbatim (overlay2's "l/" directory is nothing but short
// symlinks to layer diff directories) and cloning regular files with
// reflinkCopyFile.
func reflinkCopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			return reflinkCopyFile(path, target, info.Mode().Perm())
		default:
			return nil // sockets, devices etc. never appear in a docker data-root
		}
	})
}

// reflinkCopyFile clones src onto dst with FICLONE (the same copy-on-write
// ioctl `cp --reflink` uses) when the destination filesystem supports it --
// Lantern's data volume does (ADR-005, XFS reflink=1), so cloned layer files
// share disk blocks across every lease seeded from the same store, until one
// of them is modified. FICLONE failing for any reason (filesystem without
// reflink support, a cross-device copy, ...) falls back to a plain copy:
// slower and not deduplicated, but always correct.
func reflinkCopyFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err == nil {
		return nil
	}
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// removeTree deletes path like os.RemoveAll, first making directories
// writable if a plain removal fails (tool caches such as Go's module cache
// are read-only by design, which only root can ignore).
func removeTree(path string) error {
	err := os.RemoveAll(path)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// serialWorker runs submitted tasks one at a time in submission order. It
// bounds background disk work (measuring, deleting) to a single goroutine.
type serialWorker struct {
	mu    sync.Mutex
	tasks []func(context.Context)
	wake  chan struct{}
	busy  sync.WaitGroup // pending tasks; lets tests wait for quiescence
}

func newSerialWorker() *serialWorker {
	return &serialWorker{wake: make(chan struct{}, 1)}
}

func (w *serialWorker) submit(task func(context.Context)) {
	w.busy.Add(1)
	w.mu.Lock()
	w.tasks = append(w.tasks, task)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *serialWorker) run(ctx context.Context) {
	for {
		w.mu.Lock()
		if len(w.tasks) == 0 {
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-w.wake:
			}
			continue
		}
		task := w.tasks[0]
		w.tasks[0] = nil
		w.tasks = w.tasks[1:]
		w.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		task(ctx)
		w.busy.Done()
	}
}
