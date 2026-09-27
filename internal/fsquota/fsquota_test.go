package fsquota

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

const sampleMountInfo = `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw,errors=remount-ro
25 22 0:22 / /proc rw,nosuid,nodev,noexec,relatime shared:12 - proc proc rw
40 22 7:3 / /var/lib/lantern rw,relatime shared:30 - xfs /dev/loop3 rw,attr2,inode64,logbufs=8,logbsize=32k,prjquota
41 22 7:4 / /srv/plain rw,relatime - xfs /dev/loop4 rw,attr2,inode64,noquota
42 22 7:5 / /srv/with\040space rw,relatime master:3 propagate_from:1 - xfs /dev/loop5 rw,pquota
43 22 7:6 / /srv/acct rw,relatime - xfs /dev/loop6 rw,pqnoenforce
`

func TestParseMountInfo(t *testing.T) {
	mounts, err := parseMountInfo(strings.NewReader(sampleMountInfo))
	require.NoError(t, err)
	require.Len(t, mounts, 6)

	require.Equal(t, mountInfo{
		MountPoint:   "/var/lib/lantern",
		FSType:       "xfs",
		Source:       "/dev/loop3",
		MountOptions: []string{"rw", "relatime"},
		SuperOptions: []string{"rw", "attr2", "inode64", "logbufs=8", "logbsize=32k", "prjquota"},
	}, mounts[2])
	require.Equal(t, "/srv/with space", mounts[4].MountPoint, "octal escapes decoded")
	require.Equal(t, "/dev/loop5", mounts[4].Source, "optional fields skipped")

	_, err = parseMountInfo(strings.NewReader("1 2 3\n"))
	require.Error(t, err)
}

func TestMountForAndQuotaDetection(t *testing.T) {
	mounts, err := parseMountInfo(strings.NewReader(sampleMountInfo))
	require.NoError(t, err)

	tests := []struct {
		path       string
		mountPoint string
		enforced   bool
	}{
		{"/var/lib/lantern", "/var/lib/lantern", true},
		{"/var/lib/lantern/jobs/lnt-x-1", "/var/lib/lantern", true},
		{"/var/lib/lanternx", "/", false}, // prefix but not a path boundary
		{"/srv/plain/a", "/srv/plain", false},
		{"/srv/with space/a", "/srv/with space", true},
		{"/srv/acct", "/srv/acct", false}, // accounting only
		{"/home/x", "/", false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			m, ok := mountFor(mounts, tt.path)
			require.True(t, ok)
			require.Equal(t, tt.mountPoint, m.MountPoint)
			require.Equal(t, tt.enforced, m.projectQuotaEnforced())
		})
	}
}

func TestMountForPrefersLaterStackedMount(t *testing.T) {
	mounts := []mountInfo{
		{MountPoint: "/", FSType: "ext4"},
		{MountPoint: "/data", FSType: "ext4"},
		{MountPoint: "/data", FSType: "xfs"},
	}
	m, ok := mountFor(mounts, "/data/x")
	require.True(t, ok)
	require.Equal(t, "xfs", m.FSType)
}

func fakeMounts(root, fsType string, opts ...string) []mountInfo {
	return []mountInfo{
		{MountPoint: "/", FSType: "ext4", Source: "/dev/sda1"},
		{MountPoint: root, FSType: fsType, Source: "/dev/loop9", SuperOptions: opts},
	}
}

func TestNewXFSRejectsUnsupportedMounts(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name   string
		mounts []mountInfo
		errSub string
	}{
		{"not xfs", fakeMounts(root, "ext4", "rw"), "not xfs"},
		{"no prjquota", fakeMounts(root, "xfs", "rw", "noquota"), "prjquota"},
		{"accounting only", fakeMounts(root, "xfs", "rw", "pqnoenforce"), "prjquota"},
		{"no device", []mountInfo{{MountPoint: root, FSType: "xfs", Source: "none", SuperOptions: []string{"prjquota"}}}, "block device"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newXFS(root, tt.mounts, nil, nil)
			require.ErrorContains(t, err, tt.errSub)
		})
	}

	_, err := newXFS(filepath.Join(root, "missing"), fakeMounts(root, "xfs", "prjquota"), nil, nil)
	require.Error(t, err)
}

func TestDetectFallsBackToNoop(t *testing.T) {
	// The test host's temp dir is essentially never an XFS prjquota mount;
	// either way Detect must return something usable.
	q := Detect(t.TempDir(), nil)
	require.NotNil(t, q)
	if _, ok := q.(Noop); ok {
		require.False(t, q.Supported())
	}
}

func TestIDMapAssignIsDeterministicAndProbes(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, idMapFile)
	never := func(uint32) (bool, error) { return false, nil }

	m, err := loadIDMap(file)
	require.NoError(t, err)
	a, err := m.assign("jobs/a", never)
	require.NoError(t, err)
	require.Equal(t, projIDBase+hashPath("jobs/a")%projIDSpan, a)
	require.GreaterOrEqual(t, a, projIDBase)
	require.Less(t, a, projIDBase+projIDSpan)

	again, err := m.assign("jobs/a", func(uint32) (bool, error) { t.Fatal("must not probe"); return false, nil })
	require.NoError(t, err)
	require.Equal(t, a, again)

	// Force a collision: pretend another path already owns b's natural ID.
	natural := projIDBase + hashPath("jobs/b")%projIDSpan
	m.used[natural] = "other"
	m.ids["other"] = natural
	b, err := m.assign("jobs/b", never)
	require.NoError(t, err)
	require.Equal(t, projIDBase+(natural-projIDBase+1)%projIDSpan, b)

	// IDs the filesystem already charges are skipped, too.
	natural = projIDBase + hashPath("jobs/c")%projIDSpan
	c, err := m.assign("jobs/c", func(id uint32) (bool, error) { return id == natural, nil })
	require.NoError(t, err)
	require.NotEqual(t, natural, c)

	_, err = m.assign("jobs/d", func(uint32) (bool, error) { return false, errors.New("EPERM") })
	require.ErrorContains(t, err, "EPERM")

	require.NoError(t, m.save())
	reloaded, err := loadIDMap(file)
	require.NoError(t, err)
	require.Equal(t, m.ids, reloaded.ids)

	reloaded.release("jobs/a")
	_, ok := reloaded.lookup("jobs/a")
	require.False(t, ok)
	_, taken := reloaded.used[a]
	require.False(t, taken)
}

func TestIDMapRejectsDuplicateIDs(t *testing.T) {
	file := filepath.Join(t.TempDir(), idMapFile)
	require.NoError(t, os.WriteFile(file, []byte(`{"version":1,"ids":{"a":7,"b":7}}`), 0o600))
	_, err := loadIDMap(file)
	require.ErrorContains(t, err, "assigned to both")

	require.NoError(t, os.WriteFile(file, []byte(`{`), 0o600))
	_, err = loadIDMap(file)
	require.Error(t, err)
}

type fakeOps struct {
	trees    map[string]uint32 // dir -> project id stamped
	limits   map[uint32]int64
	usage    map[uint32]int64
	failTree error
	failLim  error
}

func newFakeOps() *fakeOps {
	return &fakeOps{trees: map[string]uint32{}, limits: map[uint32]int64{}, usage: map[uint32]int64{}}
}

func (f *fakeOps) SetProjectTree(dir string, id uint32, inherit bool) error {
	if f.failTree != nil {
		return f.failTree
	}
	f.trees[dir] = id
	return nil
}

func (f *fakeOps) SetLimit(id uint32, bytes int64) error {
	if f.failLim != nil {
		return f.failLim
	}
	if bytes == 0 {
		delete(f.limits, id)
	} else {
		f.limits[id] = bytes
	}
	return nil
}

func (f *fakeOps) Usage(id uint32) (int64, int64, error) { return f.usage[id], 0, nil }

func TestXFSSetUsageClear(t *testing.T) {
	root := t.TempDir()
	ops := newFakeOps()
	q, err := newXFS(root, fakeMounts(root, "xfs", "rw", "prjquota"), ops, nil)
	require.NoError(t, err)
	require.True(t, q.Supported())

	job := filepath.Join(root, "jobs", "lnt-a-1")
	require.NoError(t, os.MkdirAll(job, 0o755))

	require.NoError(t, q.Set(job, 25<<30))
	id, ok := q.ids.lookup("jobs/lnt-a-1")
	require.True(t, ok)
	require.Equal(t, id, ops.trees[job])
	require.Equal(t, int64(25<<30), ops.limits[id])

	// Persisted across instances.
	q2, err := newXFS(root, fakeMounts(root, "xfs", "prjquota"), ops, nil)
	require.NoError(t, err)
	id2, ok := q2.ids.lookup("jobs/lnt-a-1")
	require.True(t, ok)
	require.Equal(t, id, id2)

	// Re-setting updates the limit and keeps the id.
	require.NoError(t, q.Set(job, 10<<30))
	require.Equal(t, int64(10<<30), ops.limits[id])

	ops.usage[id] = 4096
	used, err := q.Usage(job)
	require.NoError(t, err)
	require.Equal(t, int64(4096), used)

	// Clear after deletion does not touch the tree.
	require.NoError(t, os.RemoveAll(job))
	delete(ops.trees, job)
	require.NoError(t, q.Clear(job))
	_, stamped := ops.trees[job]
	require.False(t, stamped)
	require.NotContains(t, ops.limits, id)
	_, ok = q.ids.lookup("jobs/lnt-a-1")
	require.False(t, ok)
	require.NoError(t, q.Clear(job), "idempotent")

	// Clear on a live directory detaches it from the project.
	require.NoError(t, os.MkdirAll(job, 0o755))
	require.NoError(t, q.Set(job, 1<<30))
	require.NoError(t, q.Clear(job))
	require.Equal(t, uint32(0), ops.trees[job])
}

func TestXFSRejectsBadPathsAndLimits(t *testing.T) {
	root := t.TempDir()
	q, err := newXFS(root, fakeMounts(root, "xfs", "prjquota"), newFakeOps(), nil)
	require.NoError(t, err)

	for _, p := range []string{root, filepath.Dir(root), filepath.Join(root, ".."), root + "x/a"} {
		require.ErrorContains(t, q.Set(p, 1), "not beneath", p)
	}
	require.ErrorContains(t, q.Set(filepath.Join(root, "a"), 0), "positive")
}

func TestXFSSetFailureReleasesID(t *testing.T) {
	root := t.TempDir()
	ops := newFakeOps()
	q, err := newXFS(root, fakeMounts(root, "xfs", "prjquota"), ops, nil)
	require.NoError(t, err)
	dir := filepath.Join(root, "a")
	require.NoError(t, os.Mkdir(dir, 0o755))

	ops.failLim = errors.New("EPERM")
	require.ErrorContains(t, q.Set(dir, 1<<20), "EPERM")
	_, ok := q.ids.lookup("a")
	require.False(t, ok)

	ops.failLim, ops.failTree = nil, errors.New("EOPNOTSUPP")
	require.ErrorContains(t, q.Set(dir, 1<<20), "EOPNOTSUPP")
	_, ok = q.ids.lookup("a")
	require.False(t, ok)
}

func TestXFSUsageFallsBackToWalk(t *testing.T) {
	root := t.TempDir()
	q, err := newXFS(root, fakeMounts(root, "xfs", "prjquota"), newFakeOps(), nil)
	require.NoError(t, err)
	dir := filepath.Join(root, "cache")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), make([]byte, 8192), 0o644))
	used, err := q.Usage(dir)
	require.NoError(t, err)
	require.GreaterOrEqual(t, used, int64(8192))
}

func TestNoop(t *testing.T) {
	n := NewNoop()
	require.False(t, n.Supported())
	require.NoError(t, n.Set("/nonexistent", 1))
	require.NoError(t, n.Clear("/nonexistent"))
	_, err := n.Usage(filepath.Join(t.TempDir(), "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func blocksOf(t *testing.T, path string) int64 {
	t.Helper()
	var st syscall.Stat_t
	require.NoError(t, syscall.Lstat(path, &st))
	return st.Blocks * 512
}

func TestDiskUsageCountsAllocatedBlocksOnce(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "a", "b")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	data := filepath.Join(sub, "data")
	require.NoError(t, os.WriteFile(data, make([]byte, 64*1024), 0o644))
	require.NoError(t, os.Link(data, filepath.Join(root, "hardlink")))
	require.NoError(t, os.Symlink("/etc", filepath.Join(root, "link-out")))

	sparse := filepath.Join(root, "sparse")
	f, err := os.Create(sparse)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(1<<30))
	require.NoError(t, f.Close())

	var want int64
	for _, p := range []string{root, filepath.Join(root, "a"), sub, data, filepath.Join(root, "link-out"), sparse} {
		want += blocksOf(t, p)
	}

	got, err := NewNoop().Usage(root)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Less(t, got, int64(1<<30), "sparse file counted by allocation, not size")
}
