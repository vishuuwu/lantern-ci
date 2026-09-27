package cache

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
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
