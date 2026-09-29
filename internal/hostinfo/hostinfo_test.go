package hostinfo

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
)

const fakeRoot = "testdata/host"

type fakeDocker struct {
	runtimes []string
	driver   string
	err      error
}

func (f fakeDocker) DockerInfo(context.Context) ([]string, string, error) {
	return f.runtimes, f.driver, f.err
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newProbe(opts Options) *Probe {
	if opts.Root == "" {
		opts.Root = fakeRoot
	}
	if opts.CPUCount == nil {
		opts.CPUCount = func() (int, error) { return 16, nil }
	}
	return New(opts, discard())
}

func TestFacts(t *testing.T) {
	p := newProbe(Options{
		DataDir: "/var/lib/lantern",
		Slice:   "lantern.slice",
		Docker:  fakeDocker{runtimes: []string{"runc", "sysbox-runc"}, driver: "systemd"},
	})
	f, err := p.Facts(context.Background())
	require.NoError(t, err)

	require.Equal(t, 16, f.NumCPU)
	require.Equal(t, int64(32653016*1024), f.MemTotal)
	require.True(t, f.CgroupV2)
	// system.slice 5Gi (children) + user.slice 2Gi (own) + prod.slice 3Gi;
	// lantern.slice excluded, init.scope's "max" ignored.
	require.Equal(t, int64(10<<30), f.OtherMemoryMin)
	require.Equal(t, []string{"runc", "sysbox-runc"}, f.DockerRuntimes)
	require.True(t, f.SystemdCgroup)
	require.Equal(t, "xfs", f.DataDirFS)
	require.True(t, f.XFSProjectQuota)
	require.Equal(t, "6.17.0-41-generic", f.KernelVersion)
	require.Positive(t, f.DataDirBytes, "statfs of the fake data dir's real filesystem")
}

func TestFactsDegrades(t *testing.T) {
	p := newProbe(Options{
		DataDir: "/var/lib/noquota/lantern", // does not exist: sized via its ancestor
		Docker:  fakeDocker{err: errors.New("docker down")},
	})
	f, err := p.Facts(context.Background())
	require.NoError(t, err)
	require.Nil(t, f.DockerRuntimes)
	require.False(t, f.SystemdCgroup)
	require.Equal(t, "xfs", f.DataDirFS)
	require.False(t, f.XFSProjectQuota)
	require.Positive(t, f.DataDirBytes)
	// Without Slice, lantern.slice's 8Gi counts as "other".
	require.Equal(t, int64(18<<30), f.OtherMemoryMin)
}

func TestFactsRequired(t *testing.T) {
	empty := t.TempDir()
	_, err := New(Options{Root: empty, CPUCount: func() (int, error) { return 4, nil }}, discard()).Facts(context.Background())
	require.ErrorContains(t, err, "read meminfo")

	_, err = newProbe(Options{CPUCount: func() (int, error) { return 0, errors.New("nope") }}).Facts(context.Background())
	require.ErrorContains(t, err, "count CPUs: nope")

	bad := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bad, "proc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bad, "proc/meminfo"), []byte("MemFree: 1 kB\n"), 0o644))
	_, err = New(Options{Root: bad}, discard()).Facts(context.Background())
	require.ErrorContains(t, err, "no MemTotal")
}

func TestFactsCgroupV1(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc/meminfo"), []byte("MemTotal: 1024 kB\n"), 0o644))
	f, err := New(Options{Root: root, CPUCount: func() (int, error) { return 2, nil }}, discard()).Facts(context.Background())
	require.NoError(t, err)
	require.False(t, f.CgroupV2)
	require.Zero(t, f.OtherMemoryMin)
	require.Equal(t, int64(1<<20), f.MemTotal)
}

func TestRealCPUCount(t *testing.T) {
	n, err := affinityCPUCount()
	require.NoError(t, err)
	require.Positive(t, n)
}

func TestMemAvailable(t *testing.T) {
	v, err := newProbe(Options{}).MemAvailable()
	require.NoError(t, err)
	require.Equal(t, int64(20123456*1024), v)

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc/meminfo"), []byte("MemTotal: 100 kB\n"), 0o644))
	_, err = New(Options{Root: root}, discard()).MemAvailable()
	require.ErrorContains(t, err, "no MemAvailable")

	_, err = New(Options{Root: t.TempDir()}, discard()).MemAvailable()
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestPSI(t *testing.T) {
	psi, err := newProbe(Options{}).PSI()
	require.NoError(t, err)
	require.Equal(t, core.PSI{CPU: 1.5, Memory: 12.25, IO: 40.1}, psi)

	tests := []struct {
		name, content, wantErr string
	}{
		{"missing field", "full avg10=1.00 avg60=0 avg300=0 total=0\n", "no \"some avg10\""},
		{"bad number", "some avg10=x avg60=0\n", "parse cpu pressure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "proc/pressure")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu"), []byte(tt.content), 0o644))
			_, err := New(Options{Root: root}, discard()).PSI()
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	_, err = New(Options{Root: t.TempDir()}, discard()).PSI()
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDisk(t *testing.T) {
	dir := t.TempDir()
	used, free, inodes, err := New(Options{}, discard()).Disk(dir)
	require.NoError(t, err)
	require.GreaterOrEqual(t, used, 0.0)
	require.LessOrEqual(t, used, 100.0)
	require.Positive(t, free)
	require.Greater(t, inodes, 0.0)
	require.LessOrEqual(t, inodes, 100.0)

	// Root prefixing applies to Disk as well.
	_, _, _, err = New(Options{Root: dir}, discard()).Disk("/")
	require.NoError(t, err)

	_, _, _, err = New(Options{}, discard()).Disk(filepath.Join(dir, "missing"))
	require.ErrorContains(t, err, "statfs")
}

func TestMountFor(t *testing.T) {
	p := newProbe(Options{})
	tests := []struct {
		path      string
		mountPt   string
		fsType    string
		prjQuota  bool
		superOpts []string
	}{
		{path: "/var/lib/lantern", mountPt: "/var/lib/lantern", fsType: "xfs", prjQuota: true},
		{path: "/var/lib/lantern/jobs/x", mountPt: "/var/lib/lantern", fsType: "xfs", prjQuota: true},
		{path: "/var/lib/lanternx", mountPt: "/", fsType: "ext4"}, // prefix, not a path prefix
		{path: "/var/lib/noquota", mountPt: "/var/lib/noquota", fsType: "xfs"},
		{path: "/var/lib/acct/data", mountPt: "/var/lib/acct", fsType: "xfs"}, // pqnoenforce
		{path: "/var/lib/stacked", mountPt: "/var/lib/stacked", fsType: "xfs", prjQuota: true},
		{path: "/mnt/with space/dir", mountPt: "/mnt/with space", fsType: "tmpfs"},
		{path: "/sys/fs/cgroup/x", mountPt: "/sys/fs/cgroup", fsType: "cgroup2"},
		{path: "/home", mountPt: "/", fsType: "ext4"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			m, err := p.MountFor(tt.path)
			require.NoError(t, err)
			require.Equal(t, tt.mountPt, m.MountPoint)
			require.Equal(t, tt.fsType, m.FSType)
			require.Equal(t, tt.prjQuota, m.XFSProjectQuota())
		})
	}

	_, err := New(Options{Root: t.TempDir()}, discard()).MountFor("/x")
	require.ErrorContains(t, err, "read mountinfo")
}

func TestMountForResolvesSymlinks(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proc/self"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "data/ci"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "var/lib"), 0o755))
	// Relative, because an absolute target would escape the fake root.
	require.NoError(t, os.Symlink("../../data/ci", filepath.Join(root, "var/lib/lantern")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "proc/self/mountinfo"), []byte(
		"1 0 8:1 / / rw - ext4 /dev/sda1 rw\n"+
			"2 1 8:2 / /data rw - xfs /dev/sdb1 rw,prjquota\n"), 0o644))

	m, err := New(Options{Root: root}, discard()).MountFor("/var/lib/lantern")
	require.NoError(t, err)
	require.Equal(t, "/data", m.MountPoint)
	require.True(t, m.XFSProjectQuota())
}

func TestParseMountInfoLine(t *testing.T) {
	m, ok := parseMountInfoLine(`36 35 98:0 /mnt1 /mnt\0402 rw,noatime master:1 shared:2 - ext3 /dev/root rw,errors=continue`)
	require.True(t, ok)
	require.Equal(t, Mount{
		MountPoint:   "/mnt 2",
		FSType:       "ext3",
		Source:       "/dev/root",
		Options:      []string{"rw", "noatime"},
		SuperOptions: []string{"rw", "errors=continue"},
	}, m)

	for _, bad := range []string{"", "garbage line", "1 2 3 4 5 6", "1 2 3:4 / / rw -"} {
		_, ok := parseMountInfoLine(bad)
		require.False(t, ok, bad)
	}

	require.Equal(t, `a\b`, unescapeOctal(`a\134b`))
	require.Equal(t, `tail\`, unescapeOctal(`tail\`))
	require.Equal(t, `x\9zz`, unescapeOctal(`x\9zz`))
}
