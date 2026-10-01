// Package cache implements core.CacheStore: per-repository pools of warm
// cache directories ("leases") that a job holds exclusively for its lifetime.
//
// Layout, relative to Options.Dir:
//
//	<repo>/<leaseID>/{docker,toolcache,home}   mounted into the job container
//	<repo>/<leaseID>/.lease                    JSON metadata, replaced atomically
//	.trash/                                    leases being deleted
//
// The on-disk metadata is the source of truth; the in-memory index is rebuilt
// from it on start. Deletion renames a lease into .trash (cheap, under the
// lock) and removes the tree afterwards, so large deletions never block
// Acquire.
package cache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/fastcode/lantern/internal/core"
)

// Clock abstracts time for tests.
type Clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// Options configure a Store. Zero byte caps and a zero TTL mean "unlimited".
type Options struct {
	// Dir is the cache root, normally <DataDir>/cache.
	Dir string
	// Enabled gates Acquire; when false every job runs cold. GC and Purge
	// still manage leases left on disk.
	Enabled bool
	// MaxLeasesPerRepo is the default pool size per repository.
	MaxLeasesPerRepo int
	// MaxBytesPerRepo is the default byte cap of one repository's pool.
	MaxBytesPerRepo int64
	// MaxTotalBytes caps all pools together.
	MaxTotalBytes int64
	// TTL deletes leases unused for longer than this.
	TTL time.Duration
	// SharedImageStore, when non-empty, seeds every freshly created lease's
	// docker/ data-root from this directory: a shared, read-only pool of
	// pre-pulled common base-image layers populated by the
	// lantern-image-seed-populate maintenance job (cache.sharedImages,
	// ADR-019). "" (the default) disables seeding: leases are created empty,
	// exactly as before this feature existed. A missing or not-yet-populated
	// store is not an error; it is treated the same as "".
	SharedImageStore string
}

// RepoLimits override Options for one repository (from its spec.cache).
// Zero fields fall back to the Options defaults.
type RepoLimits struct {
	MaxLeases int
	MaxBytes  int64
}

// ErrUnknownLease is returned by Release for a lease the store does not hold
// in use (already released, or never acquired from this store).
var ErrUnknownLease = errors.New("unknown lease")

type entry struct {
	meta         leaseMeta
	path         string
	quota        bool // a quota was set on path
	purge        bool // delete on release
	measureQueue bool // a measurement is queued
}

// Store is the lease-based core.CacheStore.
type Store struct {
	opts    Options
	quota   core.Quota
	clock   Clock
	log     *slog.Logger
	metrics *metrics

	mu     sync.Mutex
	repos  map[string]map[string]*entry // repo -> lease id -> entry
	limits map[string]RepoLimits

	measurer *serialWorker
	deleter  *serialWorker
	cancel   context.CancelFunc
	done     sync.WaitGroup
}

var _ core.CacheStore = (*Store)(nil)

// New opens the cache at opts.Dir, rebuilding the index from disk. Leases
// recorded as in use by a previous process stay in use until Reclaim decides
// their fate. quota, clock and reg may be nil.
func New(opts Options, quota core.Quota, clock Clock, logger *slog.Logger, reg prometheus.Registerer) (*Store, error) {
	if opts.Dir == "" {
		return nil, errors.New("cache: Dir is required")
	}
	if opts.MaxLeasesPerRepo <= 0 {
		return nil, fmt.Errorf("cache: MaxLeasesPerRepo must be positive, got %d", opts.MaxLeasesPerRepo)
	}
	if opts.MaxBytesPerRepo < 0 || opts.MaxTotalBytes < 0 || opts.TTL < 0 {
		return nil, errors.New("cache: byte caps and TTL must not be negative")
	}
	if clock == nil {
		clock = realClock{}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Store{
		opts:     opts,
		quota:    quota,
		clock:    clock,
		log:      logger.With("component", "cache"),
		repos:    map[string]map[string]*entry{},
		limits:   map[string]RepoLimits{},
		measurer: newSerialWorker(),
		deleter:  newSerialWorker(),
	}
	s.metrics = newMetrics(s)
	if reg != nil {
		if err := s.metrics.register(reg); err != nil {
			return nil, fmt.Errorf("cache: register metrics: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(opts.Dir, trashDir), 0o755); err != nil {
		return nil, fmt.Errorf("cache: %w", err)
	}
	if err := s.load(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	for _, w := range []*serialWorker{s.measurer, s.deleter} {
		s.done.Add(1)
		go func() {
			defer s.done.Done()
			w.run(ctx)
		}()
	}
	return s, nil
}

// Close stops background work. Trash left behind is emptied on next start.
func (s *Store) Close() error {
	s.cancel()
	s.done.Wait()
	return nil
}

// SetRepoLimits overrides the pool size and byte cap for one repository.
// Zero fields restore the defaults. Existing surplus leases are removed by
// the next GC, never while in use.
func (s *Store) SetRepoLimits(repoName string, l RepoLimits) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l == (RepoLimits{}) {
		delete(s.limits, repoName)
		return
	}
	s.limits[repoName] = l
}

// SetRepoCacheLimits is SetRepoLimits with plain values, so the controller
// can apply spec.cache.maxLeases/maxBytes without importing this package.
func (s *Store) SetRepoCacheLimits(repoName string, maxLeases int, maxBytes int64) {
	s.SetRepoLimits(repoName, RepoLimits{MaxLeases: maxLeases, MaxBytes: maxBytes})
}

// load rebuilds the index from disk and schedules the trash for deletion.
// Directories without valid metadata (half-created or half-deleted leases)
// are moved to the trash.
func (s *Store) load() error {
	trash := filepath.Join(s.opts.Dir, trashDir)
	leftovers, err := os.ReadDir(trash)
	if err != nil {
		return fmt.Errorf("cache: read trash: %w", err)
	}
	for _, e := range leftovers {
		s.scheduleRemoval(filepath.Join(trash, e.Name()), "")
	}

	repoDirs, err := os.ReadDir(s.opts.Dir)
	if err != nil {
		return fmt.Errorf("cache: read %s: %w", s.opts.Dir, err)
	}
	for _, rd := range repoDirs {
		if !rd.IsDir() || !validName(rd.Name()) {
			continue
		}
		repo := rd.Name()
		repoPath := filepath.Join(s.opts.Dir, repo)
		leaseDirs, err := os.ReadDir(repoPath)
		if err != nil {
			return fmt.Errorf("cache: read %s: %w", repoPath, err)
		}
		for _, ld := range leaseDirs {
			path := filepath.Join(repoPath, ld.Name())
			if !ld.IsDir() {
				continue
			}
			m, err := readMeta(path)
			if err == nil && (m.ID != ld.Name() || m.Repo != repo) {
				err = fmt.Errorf("metadata names %s/%s", m.Repo, m.ID)
			}
			if err != nil {
				s.log.Warn("discarding cache directory without valid metadata", "path", path, "err", err)
				s.scheduleRemoval(s.trashPath(path, ""), path)
				continue
			}
			removeTempMeta(path)
			s.index(&entry{meta: m, path: path, quota: s.quotaSupported()})
		}
		_ = os.Remove(repoPath) // only succeeds when empty
	}
	return nil
}

func removeTempMeta(dir string) {
	matches, _ := filepath.Glob(filepath.Join(dir, MetaFile+".tmp-*"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// Reclaim settles leases recorded as in use when the store was opened. Leases
// named in activeLeaseIDs (held by runners the controller adopted) stay in
// use; every other in-use lease is deleted, because its job was cut off and
// its contents (notably the Docker data-root) may be inconsistent.
func (s *Store) Reclaim(activeLeaseIDs []string) error {
	active := make(map[string]bool, len(activeLeaseIDs))
	for _, id := range activeLeaseIDs {
		active[id] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, leases := range s.repos {
		for _, e := range leases {
			switch {
			case active[e.meta.ID] && !e.meta.InUse:
				e.meta.InUse = true
				if err := writeMeta(e.path, e.meta); err != nil {
					errs = append(errs, err)
				}
			case !active[e.meta.ID] && e.meta.InUse:
				s.log.Info("deleting lease abandoned by a previous run", "repo", e.meta.Repo, "lease", e.meta.ID)
				s.scheduleRemoval(s.discard(e), e.path)
			}
		}
	}
	return errors.Join(errs...)
}

// Acquire hands out the most recently used free lease of repoName, or a new
// empty one while the pool is under its caps. It returns nil, nil when the
// cache is disabled or full: the job then runs cold.
func (s *Store) Acquire(ctx context.Context, repoName string) (*core.Lease, error) {
	if !s.opts.Enabled {
		return nil, nil
	}
	if !validName(repoName) {
		return nil, fmt.Errorf("cache: invalid repository name %q", repoName)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if e := s.warmest(repoName); e != nil {
		prev := e.meta
		e.meta.InUse = true
		e.meta.LastUsed = s.clock.Now()
		if err := writeMeta(e.path, e.meta); err != nil {
			e.meta = prev
			return nil, fmt.Errorf("cache: acquire %s/%s: %w", repoName, e.meta.ID, err)
		}
		s.refreshQuota(repoName, e)
		s.metrics.hits.WithLabelValues(repoName).Inc()
		return e.lease(false), nil
	}

	s.metrics.misses.WithLabelValues(repoName).Inc()
	if !s.hasRoom(repoName) {
		return nil, nil
	}
	e, err := s.create(repoName)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, nil
	}
	return e.lease(true), nil
}

func (e *entry) lease(fresh bool) *core.Lease {
	return &core.Lease{
		ID:       e.meta.ID,
		RepoName: e.meta.Repo,
		Path:     e.path,
		Fresh:    fresh,
		Bytes:    e.meta.Bytes,
	}
}

// warmest returns the most recently used free lease of repo. Caller holds mu.
func (s *Store) warmest(repo string) *entry {
	var best *entry
	for _, e := range s.repos[repo] {
		if e.meta.InUse || e.purge {
			continue
		}
		if best == nil || e.meta.LastUsed.After(best.meta.LastUsed) {
			best = e
		}
	}
	return best
}

// hasRoom reports whether repo may grow by one lease. Caller holds mu.
func (s *Store) hasRoom(repo string) bool {
	maxLeases, maxBytes := s.repoLimits(repo)
	if len(s.repos[repo]) >= maxLeases {
		return false
	}
	if maxBytes > 0 && s.repoBytes(repo) >= maxBytes {
		return false
	}
	if s.opts.MaxTotalBytes > 0 && s.totalBytes() >= s.opts.MaxTotalBytes {
		return false
	}
	return true
}

// refreshQuota re-applies the current per-lease quota to a reused lease, so
// leases created under an older, smaller quota grow with the config. Failure
// only leaves the old limit in place. Caller holds mu.
func (s *Store) refreshQuota(repo string, e *entry) {
	if !e.quota || !s.quotaSupported() {
		return
	}
	if limit := s.leaseQuota(repo); limit > 0 {
		if err := s.quota.Set(e.path, limit); err != nil {
			s.log.Warn("cannot update lease quota; keeping the old limit", "repo", repo, "lease", e.meta.ID, "err", err)
		}
	}
}

// create makes a new in-use lease. A failure to apply its quota is not an
// error: the half-made lease is removed and the job runs cold, because an
// unfenced cache could fill the volume. Caller holds mu.
func (s *Store) create(repo string) (*entry, error) {
	id, err := newLeaseID()
	if err != nil {
		return nil, fmt.Errorf("cache: %w", err)
	}
	path := filepath.Join(s.opts.Dir, repo, id)
	for _, sub := range leaseSubdirs {
		if err := os.MkdirAll(filepath.Join(path, sub), 0o755); err != nil {
			_ = removeTree(path)
			return nil, fmt.Errorf("cache: create lease for %s: %w", repo, err)
		}
	}
	e := &entry{path: path}
	if s.quotaSupported() {
		if limit := s.leaseQuota(repo); limit > 0 {
			if err := s.quota.Set(path, limit); err != nil {
				s.log.Error("cannot set lease quota; running cold", "repo", repo, "err", err)
				_ = removeTree(path)
				return nil, nil
			}
			e.quota = true
		}
	}
	if s.opts.SharedImageStore != "" {
		if err := seedSharedImages(s.opts.SharedImageStore, filepath.Join(path, DockerDir)); err != nil {
			// Never fail the lease over this: it just runs exactly as it
			// would with sharing disabled, pulling whatever wasn't seeded.
			s.log.Warn("cannot seed lease from the shared image store; it will pull images normally", "repo", repo, "lease", id, "err", err)
		}
	}
	now := s.clock.Now()
	e.meta = leaseMeta{ID: id, Repo: repo, Created: now, LastUsed: now, InUse: true}
	if err := writeMeta(path, e.meta); err != nil {
		_ = removeTree(path)
		s.clearQuota(e)
		return nil, fmt.Errorf("cache: create lease for %s: %w", repo, err)
	}
	s.index(e)
	s.log.Debug("lease created", "repo", repo, "lease", id)
	return e, nil
}

// Release returns l to its pool. An unhealthy lease, or one purged while in
// use, is deleted; a healthy one becomes the repo's warmest and its size is
// measured in the background.
func (s *Store) Release(ctx context.Context, l *core.Lease, healthy bool) error {
	if l == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.repos[l.RepoName][l.ID]
	if e == nil || !e.meta.InUse {
		return fmt.Errorf("cache: release %s/%s: %w", l.RepoName, l.ID, ErrUnknownLease)
	}
	if !healthy || e.purge {
		s.log.Debug("deleting released lease", "repo", l.RepoName, "lease", l.ID, "healthy", healthy)
		s.scheduleRemoval(s.discard(e), e.path)
		return nil
	}
	prev := e.meta
	e.meta.InUse = false
	e.meta.LastUsed = s.clock.Now()
	if err := writeMeta(e.path, e.meta); err != nil {
		// Keep it in use rather than hand out a lease whose disk state we
		// could not record; the next GC after a restart sorts it out.
		e.meta = prev
		return fmt.Errorf("cache: release %s/%s: %w", l.RepoName, l.ID, err)
	}
	s.scheduleMeasure(e)
	return nil
}

// ReleasePruned returns l to its pool with its docker/ emptied and its tool
// caches kept (for runners that ran out of disk before dockerd could prune).
func (s *Store) ReleasePruned(ctx context.Context, l *core.Lease) error {
	if l == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.repos[l.RepoName][l.ID]
	if e == nil || !e.meta.InUse {
		return fmt.Errorf("cache: release %s/%s: %w", l.RepoName, l.ID, ErrUnknownLease)
	}
	if e.purge {
		s.scheduleRemoval(s.discard(e), e.path)
		return nil
	}
	docker := filepath.Join(e.path, DockerDir)
	trash := filepath.Join(s.opts.Dir, trashDir, fmt.Sprintf("%s-%s-%s-%d", e.meta.Repo, e.meta.ID, DockerDir, s.clock.Now().UnixNano()))
	if err := os.Rename(docker, trash); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Warn("cannot prune lease; deleting it", "repo", l.RepoName, "lease", l.ID, "err", err)
		s.scheduleRemoval(s.discard(e), e.path)
		return nil
	}
	if err := os.Mkdir(docker, 0o755); err != nil {
		s.log.Warn("cannot recreate pruned lease's docker dir; deleting the lease", "repo", l.RepoName, "lease", l.ID, "err", err)
		s.scheduleRemoval(s.discard(e), e.path)
		return nil
	}
	prev := e.meta
	e.meta.InUse = false
	e.meta.LastUsed = s.clock.Now()
	if err := writeMeta(e.path, e.meta); err != nil {
		e.meta = prev
		return fmt.Errorf("cache: release %s/%s: %w", l.RepoName, l.ID, err)
	}
	s.log.Info("pruned the docker data-root of a lease that ran out of disk", "repo", l.RepoName, "lease", l.ID)
	s.deleter.submit(func(context.Context) {
		if err := removeTree(trash); err != nil {
			s.log.Warn("cannot delete pruned docker data-root", "path", trash, "err", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.repos[e.meta.Repo][e.meta.ID] == e {
			s.scheduleMeasure(e)
		}
	})
	return nil
}

// Purge deletes every lease of repoName. Leases in use are deleted when they
// are released.
func (s *Store) Purge(ctx context.Context, repoName string) error {
	if !validName(repoName) {
		return fmt.Errorf("cache: invalid repository name %q", repoName)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.repos[repoName] {
		if e.meta.InUse {
			e.purge = true
			continue
		}
		s.scheduleRemoval(s.discard(e), e.path)
	}
	_ = os.Remove(filepath.Join(s.opts.Dir, repoName))
	return nil
}

// GC deletes free leases, in order: those unused for longer than the TTL,
// the least recently used of each repository over its caps, the least
// recently used overall while the total cap is exceeded, and finally the
// least recently used overall until targetFreeBytes have been freed. Leases
// in use are never touched. Unlike Release, GC removes the trees before
// returning so the space is actually free; freed counts the last measured
// size of each deleted lease.
func (s *Store) GC(ctx context.Context, targetFreeBytes int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	type victim struct{ trash, orig string }
	var (
		freed   int64
		victims []victim
	)
	take := func(e *entry, why string) {
		s.log.Info("evicting cache lease", "repo", e.meta.Repo, "lease", e.meta.ID, "bytes", e.meta.Bytes, "reason", why)
		freed += e.meta.Bytes
		victims = append(victims, victim{s.discard(e), e.path})
	}

	s.mu.Lock()
	if s.opts.TTL > 0 {
		cutoff := s.clock.Now().Add(-s.opts.TTL)
		for _, e := range s.freeLRU("") {
			if e.meta.LastUsed.Before(cutoff) {
				take(e, "ttl")
			}
		}
	}
	for repo := range s.repos {
		maxLeases, maxBytes := s.repoLimits(repo)
		for _, e := range s.freeLRU(repo) {
			if len(s.repos[repo]) <= maxLeases && (maxBytes == 0 || s.repoBytes(repo) <= maxBytes) {
				break
			}
			take(e, "repo cap")
		}
	}
	if s.opts.MaxTotalBytes > 0 {
		for _, e := range s.freeLRU("") {
			if s.totalBytes() <= s.opts.MaxTotalBytes {
				break
			}
			take(e, "total cap")
		}
	}
	for _, e := range s.freeLRU("") {
		if freed >= targetFreeBytes {
			break
		}
		take(e, "disk pressure")
	}
	for repo, leases := range s.repos {
		if len(leases) == 0 {
			delete(s.repos, repo)
			_ = os.Remove(filepath.Join(s.opts.Dir, repo))
		}
	}
	s.mu.Unlock()

	var errs []error
	for i, v := range victims {
		if ctx.Err() != nil {
			for _, rest := range victims[i:] {
				s.scheduleRemoval(rest.trash, rest.orig)
			}
			errs = append(errs, ctx.Err())
			break
		}
		if err := removeTree(v.trash); err != nil {
			errs = append(errs, fmt.Errorf("cache: remove %s: %w", v.trash, err))
			continue
		}
		s.clearQuotaPath(v.orig)
	}
	return freed, errors.Join(errs...)
}

// Usage returns the measured bytes of each repository's pool.
func (s *Store) Usage() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int64, len(s.repos))
	for repo, leases := range s.repos {
		if len(leases) > 0 {
			out[repo] = s.repoBytes(repo)
		}
	}
	return out
}

// freeLRU lists free leases of repo ("" = all repos), least recently used
// first. Caller holds mu.
func (s *Store) freeLRU(repo string) []*entry {
	var out []*entry
	for r, leases := range s.repos {
		if repo != "" && r != repo {
			continue
		}
		for _, e := range leases {
			if !e.meta.InUse {
				out = append(out, e)
			}
		}
	}
	slices.SortFunc(out, func(a, b *entry) int {
		return cmp.Or(a.meta.LastUsed.Compare(b.meta.LastUsed), strings.Compare(a.path, b.path))
	})
	return out
}

func (s *Store) repoLimits(repo string) (maxLeases int, maxBytes int64) {
	l := s.limits[repo]
	return cmp.Or(l.MaxLeases, s.opts.MaxLeasesPerRepo), cmp.Or(l.MaxBytes, s.opts.MaxBytesPerRepo)
}

// leaseQuota lets one lease grow to the repo's whole byte cap; the repo
// total is kept by LRU eviction (enforceRepoCapLocked, GC).
func (s *Store) leaseQuota(repo string) int64 {
	_, maxBytes := s.repoLimits(repo)
	return maxBytes
}

// enforceRepoCapLocked evicts repo's LRU free leases while it is over its
// byte cap. Caller holds mu.
func (s *Store) enforceRepoCapLocked(repo string) {
	_, maxBytes := s.repoLimits(repo)
	if maxBytes <= 0 {
		return
	}
	for _, e := range s.freeLRU(repo) {
		if s.repoBytes(repo) <= maxBytes {
			return
		}
		s.log.Info("evicting cache lease", "repo", repo, "lease", e.meta.ID, "bytes", e.meta.Bytes, "reason", "repo cap")
		s.scheduleRemoval(s.discard(e), e.path)
	}
}

func (s *Store) repoBytes(repo string) int64 {
	var n int64
	for _, e := range s.repos[repo] {
		n += e.meta.Bytes
	}
	return n
}

func (s *Store) totalBytes() int64 {
	var n int64
	for repo := range s.repos {
		n += s.repoBytes(repo)
	}
	return n
}

func (s *Store) index(e *entry) {
	leases := s.repos[e.meta.Repo]
	if leases == nil {
		leases = map[string]*entry{}
		s.repos[e.meta.Repo] = leases
	}
	leases[e.meta.ID] = e
}

// discard removes e from the index and moves its directory into the trash,
// returning the path to delete. Caller holds mu (or is still loading).
func (s *Store) discard(e *entry) string {
	delete(s.repos[e.meta.Repo], e.meta.ID)
	return s.trashPath(e.path, e.meta.Repo)
}

// trashPath renames path into the trash. If that fails (e.g. the trash is on
// another filesystem) the metadata is removed first, so a restart never
// resurrects a half-deleted lease, and the tree is deleted in place.
func (s *Store) trashPath(path, repo string) string {
	name := fmt.Sprintf("%s-%s-%d", cmp.Or(repo, "orphan"), filepath.Base(path), s.clock.Now().UnixNano())
	dst := filepath.Join(s.opts.Dir, trashDir, name)
	if err := os.Rename(path, dst); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.Warn("cannot move lease to trash; deleting in place", "path", path, "err", err)
		}
		_ = os.Remove(filepath.Join(path, MetaFile))
		return path
	}
	return dst
}

// scheduleRemoval deletes target in the background, then releases the quota
// held for orig (clearing after deletion avoids re-tagging every file).
func (s *Store) scheduleRemoval(target, orig string) {
	s.deleter.submit(func(context.Context) {
		if err := removeTree(target); err != nil {
			s.log.Warn("cannot delete cache directory", "path", target, "err", err)
			return
		}
		if orig != "" {
			s.clearQuotaPath(orig)
		}
	})
}

func (s *Store) scheduleMeasure(e *entry) {
	if e.measureQueue {
		return
	}
	e.measureQueue = true
	s.measurer.submit(func(ctx context.Context) { s.measure(ctx, e) })
}

// measure updates e's size. It runs without the lock; a lease acquired
// meanwhile just gets an approximate figure.
func (s *Store) measure(ctx context.Context, e *entry) {
	s.mu.Lock()
	e.measureQueue = false
	repo, id := e.meta.Repo, e.meta.ID
	live := s.repos[repo][id] == e
	s.mu.Unlock()
	if !live {
		return
	}
	var (
		n   int64
		err error
	)
	if e.quota && s.quotaSupported() {
		n, err = s.quota.Usage(e.path)
	} else {
		n, err = diskUsage(ctx, e.path)
	}
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("cannot measure lease", "repo", repo, "lease", id, "err", err)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repos[repo][id] != e {
		return
	}
	e.meta.Bytes = n
	if err := writeMeta(e.path, e.meta); err != nil {
		s.log.Warn("cannot record lease size", "repo", e.meta.Repo, "lease", e.meta.ID, "err", err)
	}
	s.enforceRepoCapLocked(repo)
}

func (s *Store) quotaSupported() bool { return s.quota != nil && s.quota.Supported() }

func (s *Store) clearQuota(e *entry) {
	if e.quota {
		s.clearQuotaPath(e.path)
	}
}

func (s *Store) clearQuotaPath(path string) {
	if !s.quotaSupported() {
		return
	}
	if err := s.quota.Clear(path); err != nil {
		s.log.Warn("cannot clear lease quota", "path", path, "err", err)
	}
}
