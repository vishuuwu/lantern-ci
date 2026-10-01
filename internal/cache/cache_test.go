package cache

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeQuota records calls and reports usage from a settable map.
type fakeQuota struct {
	mu      sync.Mutex
	set     map[string]int64
	cleared []string
	usage   map[string]int64
	setErr  error
}

func newFakeQuota() *fakeQuota {
	return &fakeQuota{set: map[string]int64{}, usage: map[string]int64{}}
}

func (q *fakeQuota) Supported() bool { return true }

func (q *fakeQuota) Set(path string, bytes int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.setErr != nil {
		return q.setErr
	}
	q.set[path] = bytes
	return nil
}

func (q *fakeQuota) Clear(path string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.set, path)
	q.cleared = append(q.cleared, path)
	return nil
}

func (q *fakeQuota) Usage(path string) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.usage[path], nil
}

func (q *fakeQuota) Cleared() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.cleared...)
}

func defaultOpts(dir string) Options {
	return Options{Dir: dir, Enabled: true, MaxLeasesPerRepo: 2, MaxBytesPerRepo: 1 << 30, TTL: time.Hour}
}

func newStore(t *testing.T, opts Options, q core.Quota, clock Clock) *Store {
	t.Helper()
	s, err := New(opts, q, clock, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

// settle waits until background measurement and deletion are idle.
func settle(s *Store) {
	s.measurer.busy.Wait()
	s.deleter.busy.Wait()
}

func acquire(t *testing.T, s *Store, repo string) *core.Lease {
	t.Helper()
	l, err := s.Acquire(context.Background(), repo)
	require.NoError(t, err)
	require.NotNil(t, l)
	return l
}

func release(t *testing.T, s *Store, l *core.Lease, healthy bool) {
	t.Helper()
	require.NoError(t, s.Release(context.Background(), l, healthy))
	settle(s)
}

func writeBytes(t *testing.T, l *core.Lease, n int) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(l.Path, DockerDir, "blob"), make([]byte, n), 0o644))
}

func metaOf(t *testing.T, l *core.Lease) leaseMeta {
	t.Helper()
	m, err := readMeta(l.Path)
	require.NoError(t, err)
	return m
}

func TestNewValidatesOptions(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name string
		opts Options
	}{
		{"no dir", Options{MaxLeasesPerRepo: 1}},
		{"no leases", Options{Dir: dir}},
		{"negative bytes", Options{Dir: dir, MaxLeasesPerRepo: 1, MaxBytesPerRepo: -1}},
		{"negative ttl", Options{Dir: dir, MaxLeasesPerRepo: 1, TTL: -time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.opts, nil, nil, nil, nil)
			require.Error(t, err)
		})
	}
}

func TestAcquireDisabledRunsCold(t *testing.T) {
	opts := defaultOpts(t.TempDir())
	opts.Enabled = false
	s := newStore(t, opts, nil, nil)
	l, err := s.Acquire(context.Background(), "repo")
	require.NoError(t, err)
	require.Nil(t, l)
}

func TestAcquireRejectsUnsafeRepoNames(t *testing.T) {
	s := newStore(t, defaultOpts(t.TempDir()), nil, nil)
	for _, name := range []string{"", "..", ".trash", "a/b", "UPPER"} {
		_, err := s.Acquire(context.Background(), name)
		require.Error(t, err, name)
		require.Error(t, s.Purge(context.Background(), name), name)
	}
}

func TestAcquireCreatesFreshLease(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock()
	s := newStore(t, defaultOpts(dir), nil, clock)

	l := acquire(t, s, "repo")
	require.True(t, l.Fresh)
	require.Equal(t, "repo", l.RepoName)
	require.Equal(t, filepath.Join(dir, "repo", l.ID), l.Path)
	for _, sub := range []string{DockerDir, ToolCacheDir, HomeDir} {
		require.DirExists(t, filepath.Join(l.Path, sub))
	}
	m := metaOf(t, l)
	require.Equal(t, leaseMeta{ID: l.ID, Repo: "repo", Created: clock.Now(), LastUsed: clock.Now(), InUse: true}, m)

	matches, err := filepath.Glob(filepath.Join(l.Path, MetaFile+".tmp-*"))
	require.NoError(t, err)
	require.Empty(t, matches, "atomic write leaves no temp files")
}

func TestReleaseHealthyKeepsAndMeasures(t *testing.T) {
	clock := newFakeClock()
	s := newStore(t, defaultOpts(t.TempDir()), nil, clock)

	l := acquire(t, s, "repo")
	writeBytes(t, l, 64<<10)
	clock.Advance(time.Minute)
	release(t, s, l, true)

	m := metaOf(t, l)
	require.False(t, m.InUse)
	require.Equal(t, clock.Now(), m.LastUsed)
	require.GreaterOrEqual(t, m.Bytes, int64(64<<10))
	require.Equal(t, map[string]int64{"repo": m.Bytes}, s.Usage())

	again := acquire(t, s, "repo")
	require.Equal(t, l.ID, again.ID)
	require.False(t, again.Fresh)
	require.Equal(t, m.Bytes, again.Bytes)
}

func TestAcquirePrefersWarmestFreeLease(t *testing.T) {
	clock := newFakeClock()
	opts := defaultOpts(t.TempDir())
	opts.MaxLeasesPerRepo = 3
	s := newStore(t, opts, nil, clock)

	a := acquire(t, s, "repo")
	b := acquire(t, s, "repo")
	c := acquire(t, s, "repo")
	release(t, s, b, true)
	clock.Advance(time.Minute)
	release(t, s, a, true) // a is now the most recently used
	clock.Advance(time.Minute)

	got := acquire(t, s, "repo")
	require.Equal(t, a.ID, got.ID)
	got2 := acquire(t, s, "repo")
	require.Equal(t, b.ID, got2.ID)
	require.NotEqual(t, c.ID, got2.ID)

	// Pools are per repository.
	other := acquire(t, s, "other")
	require.True(t, other.Fresh)
}

func TestAcquireAtCapsRunsCold(t *testing.T) {
	tests := []struct {
		name         string
		opts         func(*Options)
		limit        *RepoLimits
		fill         int // bytes written to the first lease before releasing it
		capAfterFill int64
		want         bool
	}{
		{name: "lease count", opts: func(o *Options) { o.MaxLeasesPerRepo = 1 }},
		{name: "repo bytes", opts: func(o *Options) { o.MaxLeasesPerRepo = 4 }, fill: 8192, capAfterFill: 4096},
		{name: "total bytes", opts: func(o *Options) { o.MaxLeasesPerRepo = 4; o.MaxTotalBytes = 4096 }, fill: 8192},
		{name: "repo override", opts: func(o *Options) { o.MaxLeasesPerRepo = 4 }, limit: &RepoLimits{MaxLeases: 1}},
		{name: "room left", opts: func(o *Options) { o.MaxLeasesPerRepo = 4 }, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := defaultOpts(t.TempDir())
			tt.opts(&opts)
			s := newStore(t, opts, nil, nil)
			if tt.limit != nil {
				s.SetRepoLimits("repo", *tt.limit)
			}
			first := acquire(t, s, "repo")
			if tt.fill > 0 {
				writeBytes(t, first, tt.fill)
				release(t, s, first, true)
				_ = acquire(t, s, "repo") // take it again so none is free
			}
			if tt.capAfterFill > 0 {
				s.SetRepoLimits("repo", RepoLimits{MaxBytes: tt.capAfterFill})
			}
			l, err := s.Acquire(context.Background(), "repo")
			require.NoError(t, err)
			require.Equal(t, tt.want, l != nil)
		})
	}
}

func TestReleaseUnhealthyDeletes(t *testing.T) {
	s := newStore(t, defaultOpts(t.TempDir()), nil, nil)
	l := acquire(t, s, "repo")
	writeBytes(t, l, 1024)
	release(t, s, l, false)

	require.NoDirExists(t, l.Path)
	require.Empty(t, s.Usage())
	trash, err := os.ReadDir(filepath.Join(s.opts.Dir, trashDir))
	require.NoError(t, err)
	require.Empty(t, trash)

	next := acquire(t, s, "repo")
	require.True(t, next.Fresh)
	require.NotEqual(t, l.ID, next.ID)
}

func TestReleaseErrors(t *testing.T) {
	s := newStore(t, defaultOpts(t.TempDir()), nil, nil)
	require.NoError(t, s.Release(context.Background(), nil, true))

	l := acquire(t, s, "repo")
	release(t, s, l, true)
	err := s.Release(context.Background(), l, true)
	require.ErrorIs(t, err, ErrUnknownLease, "double release")

	err = s.Release(context.Background(), &core.Lease{ID: "nope", RepoName: "repo"}, true)
	require.ErrorIs(t, err, ErrUnknownLease)
}

func TestPurge(t *testing.T) {
	s := newStore(t, defaultOpts(t.TempDir()), nil, nil)
	free := acquire(t, s, "repo")
	busy := acquire(t, s, "repo")
	release(t, s, free, true)
	keep := acquire(t, s, "other")

	require.NoError(t, s.Purge(context.Background(), "repo"))
	settle(s)
	require.NoDirExists(t, free.Path)
	require.DirExists(t, busy.Path, "in-use lease survives until released")

	l, err := s.Acquire(context.Background(), "repo")
	require.NoError(t, err)
	require.NotNil(t, l)
	require.True(t, l.Fresh, "purged leases are never handed out again")

	release(t, s, busy, true)
	require.NoDirExists(t, busy.Path, "released after purge means deleted")
	require.DirExists(t, keep.Path)
}

func TestGC(t *testing.T) {
	tests := []struct {
		name      string
		opts      func(*Options)
		limits    map[string]RepoLimits
		leases    []gcLease
		target    int64
		wantKept  []int // indexes into leases
		wantFreed int64
	}{
		{
			name:      "ttl expired",
			leases:    []gcLease{{"a", 10, 2 * time.Hour, false}, {"a", 20, 30 * time.Minute, false}, {"b", 40, 3 * time.Hour, true}},
			wantKept:  []int{1, 2},
			wantFreed: 10,
		},
		{
			name:      "repo lease cap lowered",
			limits:    map[string]RepoLimits{"a": {MaxLeases: 1}},
			leases:    []gcLease{{"a", 10, 3 * time.Minute, false}, {"a", 20, 2 * time.Minute, false}, {"a", 30, time.Minute, false}},
			wantKept:  []int{2},
			wantFreed: 30,
		},
		{
			name:      "repo byte cap lowered",
			limits:    map[string]RepoLimits{"a": {MaxBytes: 50}},
			leases:    []gcLease{{"a", 30, 3 * time.Minute, false}, {"a", 30, 2 * time.Minute, false}, {"b", 30, time.Minute, false}},
			wantKept:  []int{1, 2},
			wantFreed: 30,
		},
		{
			name:      "total cap across repos",
			opts:      func(o *Options) { o.MaxTotalBytes = 60 },
			leases:    []gcLease{{"a", 30, 3 * time.Minute, false}, {"b", 30, 2 * time.Minute, false}, {"a", 30, time.Minute, false}},
			wantKept:  []int{1, 2},
			wantFreed: 30,
		},
		{
			name:      "target by global lru",
			leases:    []gcLease{{"a", 30, 1 * time.Minute, false}, {"b", 30, 5 * time.Minute, false}, {"b", 30, 4 * time.Minute, false}},
			target:    40,
			wantKept:  []int{0},
			wantFreed: 60,
		},
		{
			name:      "in-use leases are never touched",
			opts:      func(o *Options) { o.MaxTotalBytes = 10 },
			leases:    []gcLease{{"a", 30, 3 * time.Hour, true}, {"b", 30, 3 * time.Hour, true}},
			target:    1 << 40,
			wantKept:  []int{0, 1},
			wantFreed: 0,
		},
		{
			name:      "nothing to do",
			leases:    []gcLease{{"a", 30, time.Minute, false}},
			wantKept:  []int{0},
			wantFreed: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := newFakeClock()
			q := newFakeQuota()
			opts := defaultOpts(t.TempDir())
			opts.MaxLeasesPerRepo = 4
			opts.MaxBytesPerRepo = 1 << 20
			if tt.opts != nil {
				tt.opts(&opts)
			}
			s := newStore(t, opts, q, clock)

			held := make([]*core.Lease, len(tt.leases))
			for i, l := range tt.leases {
				held[i] = acquire(t, s, l.repo)
			}
			// Release leases oldest first, so that at base+oldest each is
			// exactly as old as specified.
			base, oldest := clock.Now(), oldestAge(tt.leases)
			for _, i := range oldestFirst(tt.leases) {
				l := tt.leases[i]
				clock.Set(base.Add(oldest - l.age))
				q.usage[held[i].Path] = l.bytes
				if l.inUse {
					setBytes(s, held[i], l.bytes)
				} else {
					release(t, s, held[i], true)
				}
			}
			clock.Set(base.Add(oldest))
			for repo, lim := range tt.limits {
				s.SetRepoLimits(repo, lim)
			}

			freed, err := s.GC(context.Background(), tt.target)
			require.NoError(t, err)
			require.Equal(t, tt.wantFreed, freed)
			settle(s)
			kept := map[int]bool{}
			for _, i := range tt.wantKept {
				kept[i] = true
			}
			for i, l := range held {
				if kept[i] {
					require.DirExists(t, l.Path, "lease %d", i)
				} else {
					require.NoDirExists(t, l.Path, "lease %d", i)
					require.Contains(t, q.Cleared(), l.Path, "quota released for lease %d", i)
				}
			}
		})
	}
}

// setBytes records a size for an in-use lease, as a measurement would.
func setBytes(s *Store, l *core.Lease, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repos[l.RepoName][l.ID].meta.Bytes = n
}

type gcLease struct {
	repo  string
	bytes int64
	age   time.Duration // since last use
	inUse bool
}

func oldestAge(ls []gcLease) time.Duration {
	var m time.Duration
	for _, l := range ls {
		m = max(m, l.age)
	}
	return m
}

// oldestFirst returns indexes of ls ordered by descending age.
func oldestFirst(ls []gcLease) []int {
	idx := make([]int, len(ls))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int { return cmp.Compare(ls[b].age, ls[a].age) })
	return idx
}

func TestGCHonoursCancelledContext(t *testing.T) {
	s := newStore(t, defaultOpts(t.TempDir()), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.GC(ctx, 1)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRestartRebuildsIndexAndReclaims(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock()
	opts := defaultOpts(dir)
	opts.MaxLeasesPerRepo = 4

	s1, err := New(opts, nil, clock, nil, nil)
	require.NoError(t, err)
	free := acquire(t, s1, "repo")
	adopted := acquire(t, s1, "repo")
	abandoned := acquire(t, s1, "repo")
	writeBytes(t, free, 4096)
	release(t, s1, free, true)
	idle := acquire(t, s1, "other")
	release(t, s1, idle, true)
	require.NoError(t, s1.Close())

	// Debris a crash can leave behind.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "repo", "half-made", DockerDir), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, trashDir, "old", "x"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(free.Path, MetaFile+".tmp-1"), nil, 0o644))

	s2 := newStore(t, opts, nil, clock)
	settle(s2)
	require.NoDirExists(t, filepath.Join(dir, "repo", "half-made"))
	require.NoDirExists(t, filepath.Join(dir, trashDir, "old"))
	require.NoFileExists(t, filepath.Join(free.Path, MetaFile+".tmp-1"))
	require.Equal(t, metaOf(t, free).Bytes, s2.Usage()["repo"])

	// Before Reclaim, leases recorded in use are not handed out.
	got := acquire(t, s2, "repo")
	require.Equal(t, free.ID, got.ID)
	release(t, s2, got, true)

	require.NoError(t, s2.Reclaim([]string{adopted.ID, idle.ID}))
	settle(s2)
	require.DirExists(t, adopted.Path)
	require.NoDirExists(t, abandoned.Path)
	require.True(t, metaOf(t, adopted).InUse)
	require.True(t, metaOf(t, idle).InUse, "a free lease named active becomes in use")

	release(t, s2, &core.Lease{ID: adopted.ID, RepoName: "repo"}, true)
	require.False(t, metaOf(t, adopted).InUse)
}

func TestQuota(t *testing.T) {
	q := newFakeQuota()
	opts := defaultOpts(t.TempDir())
	opts.MaxLeasesPerRepo = 4
	opts.MaxBytesPerRepo = 40 << 30
	s := newStore(t, opts, q, nil)

	l := acquire(t, s, "repo")
	require.Equal(t, int64(40<<30), q.set[l.Path])

	q.usage[l.Path] = 12345
	release(t, s, l, true)
	require.Equal(t, int64(12345), s.Usage()["repo"], "size comes from the quota when available")

	s.SetRepoLimits("small", RepoLimits{MaxLeases: 2, MaxBytes: 1 << 30})
	small := acquire(t, s, "small")
	require.Equal(t, int64(1<<30), q.set[small.Path])

	got := acquire(t, s, "repo")
	release(t, s, got, false)
	require.Contains(t, q.Cleared(), l.Path)
}

func TestQuotaFailureRunsCold(t *testing.T) {
	q := newFakeQuota()
	q.setErr = errors.New("no project ids left")
	dir := t.TempDir()
	s := newStore(t, defaultOpts(dir), q, nil)

	l, err := s.Acquire(context.Background(), "repo")
	require.NoError(t, err)
	require.Nil(t, l)
	entries, err := os.ReadDir(filepath.Join(dir, "repo"))
	require.NoError(t, err)
	require.Empty(t, entries, "half-made lease is removed")
	require.Empty(t, s.Usage())
}

func TestMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	opts := defaultOpts(t.TempDir())
	opts.MaxLeasesPerRepo = 1
	s, err := New(opts, nil, nil, nil, reg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	l := acquire(t, s, "repo") // miss (fresh)
	writeBytes(t, l, 8192)
	_, err = s.Acquire(context.Background(), "repo") // miss (at cap)
	require.NoError(t, err)
	release(t, s, l, true)
	_ = acquire(t, s, "repo") // hit

	values := map[string]float64{}
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		for _, m := range f.GetMetric() {
			require.Equal(t, "repo", m.GetLabel()[0].GetValue())
			switch {
			case m.GetCounter() != nil:
				values[f.GetName()] = m.GetCounter().GetValue()
			case m.GetGauge() != nil:
				values[f.GetName()] = m.GetGauge().GetValue()
			}
		}
	}
	require.Equal(t, 1.0, values["lantern_cache_hits_total"])
	require.Equal(t, 2.0, values["lantern_cache_misses_total"])
	require.GreaterOrEqual(t, values["lantern_cache_bytes"], 8192.0)

	_, err = New(opts, nil, nil, nil, reg)
	require.Error(t, err, "double registration is reported, not panicked")
}

func TestConcurrentAcquireReleaseIsExclusive(t *testing.T) {
	opts := defaultOpts(t.TempDir())
	opts.MaxLeasesPerRepo = 3
	s := newStore(t, opts, nil, nil)

	var (
		mu     sync.Mutex
		holder = map[string]int{}
		wg     sync.WaitGroup
	)
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 25 {
				l, err := s.Acquire(context.Background(), "repo")
				if err != nil {
					t.Error(err)
					return
				}
				if l == nil {
					continue
				}
				mu.Lock()
				if other, ok := holder[l.ID]; ok {
					t.Errorf("lease %s held by %d and %d", l.ID, other, w)
				}
				holder[l.ID] = w
				mu.Unlock()

				mu.Lock()
				delete(holder, l.ID)
				mu.Unlock()
				if err := s.Release(context.Background(), l, i%7 != 0); err != nil {
					t.Error(err)
				}
				_ = s.Usage()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 10 {
			if _, err := s.GC(context.Background(), 0); err != nil {
				t.Error(err)
			}
		}
	}()
	wg.Wait()
	settle(s)
	require.LessOrEqual(t, len(s.repos["repo"]), 3)
}

func TestRemoveTreeHandlesReadOnlyDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	ro := filepath.Join(root, "mod", "pkg")
	require.NoError(t, os.MkdirAll(ro, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ro, "f"), []byte("x"), 0o444))
	require.NoError(t, os.Chmod(ro, 0o555))
	require.NoError(t, os.Chmod(filepath.Dir(ro), 0o555))

	require.NoError(t, removeTree(root))
	require.NoDirExists(t, root)
}

func TestDiskUsageCountsHardLinksOnce(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a")
	require.NoError(t, os.WriteFile(f, make([]byte, 64<<10), 0o644))
	one, err := diskUsage(context.Background(), dir)
	require.NoError(t, err)
	require.NoError(t, os.Link(f, filepath.Join(dir, "b")))
	two, err := diskUsage(context.Background(), dir)
	require.NoError(t, err)
	require.Equal(t, one, two)
}

func TestSetRepoCacheLimitsCapsThePool(t *testing.T) {
	s, err := New(Options{Dir: t.TempDir(), Enabled: true, MaxLeasesPerRepo: 4}, nil, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.SetRepoCacheLimits("app", 1, 0)
	l, err := s.Acquire(context.Background(), "app")
	require.NoError(t, err)
	require.NotNil(t, l)
	l2, err := s.Acquire(context.Background(), "app")
	require.NoError(t, err)
	require.Nil(t, l2, "spec.cache.maxLeases=1 allows one lease")

	s.SetRepoCacheLimits("app", 0, 0) // back to the default of 4
	l2, err = s.Acquire(context.Background(), "app")
	require.NoError(t, err)
	require.NotNil(t, l2)
}

func TestReleaseEnforcesRepoCap(t *testing.T) {
	clock := newFakeClock()
	opts := defaultOpts(t.TempDir())
	opts.MaxLeasesPerRepo = 4
	opts.MaxBytesPerRepo = 256 << 10
	s := newStore(t, opts, nil, clock)

	a := acquire(t, s, "repo")
	b := acquire(t, s, "repo")
	c := acquire(t, s, "repo")
	for _, l := range []*core.Lease{a, b, c} {
		writeBytes(t, l, 100<<10)
	}
	release(t, s, a, true)
	clock.Advance(time.Minute)
	release(t, s, b, true)
	require.DirExists(t, a.Path, "200KiB is under the 256KiB cap")
	clock.Advance(time.Minute)

	release(t, s, c, true)
	require.NoDirExists(t, a.Path, "least recently used lease evicted")
	require.DirExists(t, b.Path)
	require.DirExists(t, c.Path)
	require.LessOrEqual(t, s.Usage()["repo"], int64(256<<10))

	b2 := acquire(t, s, "repo")
	require.Equal(t, c.ID, b2.ID, "warmest first")
	d := acquire(t, s, "repo")
	writeBytes(t, d, 200<<10)
	release(t, s, d, true)
	require.DirExists(t, c.Path, "in use")
	require.NoDirExists(t, b.Path, "the only free lease older than d")
}

func TestReleasePrunedKeepsLease(t *testing.T) {
	clock := newFakeClock()
	s := newStore(t, defaultOpts(t.TempDir()), nil, clock)
	ctx := context.Background()

	l := acquire(t, s, "repo")
	writeBytes(t, l, 128<<10)
	require.NoError(t, os.WriteFile(filepath.Join(l.Path, ToolCacheDir, "go.tgz"), []byte("go"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(l.Path, HomeDir, "pip"), []byte("pip"), 0o644))
	clock.Advance(time.Minute)

	require.NoError(t, s.ReleasePruned(ctx, l))
	settle(s)
	settle(s) // the measure is queued by the deleter

	require.DirExists(t, filepath.Join(l.Path, DockerDir))
	require.NoFileExists(t, filepath.Join(l.Path, DockerDir, "blob"))
	require.FileExists(t, filepath.Join(l.Path, ToolCacheDir, "go.tgz"))
	require.FileExists(t, filepath.Join(l.Path, HomeDir, "pip"))
	m := metaOf(t, l)
	require.False(t, m.InUse)
	require.Equal(t, clock.Now(), m.LastUsed)
	require.Less(t, m.Bytes, int64(128<<10), "measured without the old data-root")
	trash, err := os.ReadDir(filepath.Join(s.opts.Dir, trashDir))
	require.NoError(t, err)
	require.Empty(t, trash)

	again := acquire(t, s, "repo")
	require.Equal(t, l.ID, again.ID, "the lease stays warm")

	require.ErrorIs(t, s.ReleasePruned(ctx, &core.Lease{ID: "nope", RepoName: "repo"}), ErrUnknownLease)

	require.NoError(t, s.Purge(ctx, "repo"))
	require.NoError(t, s.ReleasePruned(ctx, again))
	settle(s)
	require.NoDirExists(t, l.Path)
}

func TestReusedLeaseGetsCurrentQuota(t *testing.T) {
	dir := t.TempDir()
	q := newFakeQuota()
	opts := Options{Dir: dir, Enabled: true, MaxLeasesPerRepo: 4, MaxBytesPerRepo: 10 << 30}
	old, err := New(opts, q, nil, nil, nil)
	require.NoError(t, err)
	l, err := old.Acquire(context.Background(), "app")
	require.NoError(t, err)
	require.NoError(t, old.Release(context.Background(), l, true))
	settle(old)
	require.NoError(t, old.Close())

	// A newer config raises the per-lease quota; the existing lease picks it
	// up when it is next used instead of keeping its old limit.
	opts.MaxBytesPerRepo = 40 << 30
	s := newStore(t, opts, q, nil)
	again, err := s.Acquire(context.Background(), "app")
	require.NoError(t, err)
	require.Equal(t, l.ID, again.ID)
	q.mu.Lock()
	defer q.mu.Unlock()
	require.Equal(t, int64(40<<30), q.set[again.Path])
}

// writeStoreFile creates a small file at <store>/<sub>/<rel> with the given
// content, for building a fake shared image store in tests.
func writeStoreFile(t *testing.T, store, sub, rel, content string) {
	t.Helper()
	p := filepath.Join(store, sub, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
}

func TestAcquireSeedsFromSharedImageStore(t *testing.T) {
	store := t.TempDir()
	writeStoreFile(t, store, "overlay2", "abc123/link", "layer-data")
	writeStoreFile(t, store, "image", "overlay2/layerdb/sha256/deadbeef/diff", "sha256:deadbeef")
	writeStoreFile(t, store, "containerd", "daemon/io.containerd.content.v1.content/blobs/sha256/deadbeef", "blob")
	// containerd metadata is irrelevant to seeding and must not be touched.
	writeStoreFile(t, store, "containers", "someid/config.v2.json", "not seeded")

	opts := defaultOpts(t.TempDir())
	opts.SharedImageStore = store
	s := newStore(t, opts, nil, nil)

	l := acquire(t, s, "repo")
	for _, want := range []string{
		filepath.Join(DockerDir, "overlay2", "abc123", "link"),
		filepath.Join(DockerDir, "image", "overlay2", "layerdb", "sha256", "deadbeef", "diff"),
		filepath.Join(DockerDir, "containerd", "daemon", "io.containerd.content.v1.content", "blobs", "sha256", "deadbeef"),
	} {
		require.FileExists(t, filepath.Join(l.Path, want))
	}
	require.NoFileExists(t, filepath.Join(l.Path, DockerDir, "containers", "someid", "config.v2.json"))
}

func TestAcquireSeedsSymlinksVerbatim(t *testing.T) {
	store := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(store, "overlay2", "l"), 0o755))
	writeStoreFile(t, store, "overlay2", "abc123/diff/file", "content")
	require.NoError(t, os.Symlink("../abc123/diff", filepath.Join(store, "overlay2", "l", "SHORTID")))

	opts := defaultOpts(t.TempDir())
	opts.SharedImageStore = store
	s := newStore(t, opts, nil, nil)
	l := acquire(t, s, "repo")

	link := filepath.Join(l.Path, DockerDir, "overlay2", "l", "SHORTID")
	target, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "../abc123/diff", target)
}

// TestAcquireWithoutSharedImageStoreIsUnaffected is a regression guard:
// SharedImageStore defaults to "" ("" meaning disabled), and a fresh lease's
// docker/ directory must stay exactly as empty as it was before this
// feature existed.
func TestAcquireWithoutSharedImageStoreIsUnaffected(t *testing.T) {
	s := newStore(t, defaultOpts(t.TempDir()), nil, nil)
	l := acquire(t, s, "repo")
	entries, err := os.ReadDir(filepath.Join(l.Path, DockerDir))
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestAcquireSharedImageStoreMissingFailsClosed proves the fail-closed
// requirement: a configured store that doesn't exist (never populated, or
// deleted) never fails lease creation, just leaves docker/ empty.
func TestAcquireSharedImageStoreMissingFailsClosed(t *testing.T) {
	opts := defaultOpts(t.TempDir())
	opts.SharedImageStore = filepath.Join(t.TempDir(), "never-populated")
	s := newStore(t, opts, nil, nil)
	l, err := s.Acquire(context.Background(), "repo")
	require.NoError(t, err)
	require.NotNil(t, l)
	entries, err := os.ReadDir(filepath.Join(l.Path, DockerDir))
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestAcquireSharedImageStorePartialSeedsWhatExists: a store with only some
// subtrees present (e.g. an interrupted populate run before the first
// atomic swap) seeds what's there and skips the rest, rather than failing.
func TestAcquireSharedImageStorePartialSeedsWhatExists(t *testing.T) {
	store := t.TempDir()
	writeStoreFile(t, store, "overlay2", "abc123/link", "layer-data")

	opts := defaultOpts(t.TempDir())
	opts.SharedImageStore = store
	s := newStore(t, opts, nil, nil)
	l := acquire(t, s, "repo")
	require.FileExists(t, filepath.Join(l.Path, DockerDir, "overlay2", "abc123", "link"))
	require.NoDirExists(t, filepath.Join(l.Path, DockerDir, "image"))
}

func TestReflinkCopyFileFallsBackAcrossFilesystems(t *testing.T) {
	// /proc is reliably a different (pseudo) filesystem from a tmp dir, so
	// FICLONE cannot apply; this exercises the plain-copy fallback path.
	// /proc/sys/kernel/osrelease, unlike most of /proc, does not change
	// between reads within a test run.
	const src = "/proc/sys/kernel/osrelease"
	want, err := os.ReadFile(src)
	require.NoError(t, err)
	dir := t.TempDir()
	dst := filepath.Join(dir, "osrelease")
	require.NoError(t, reflinkCopyFile(src, dst, 0o644))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
