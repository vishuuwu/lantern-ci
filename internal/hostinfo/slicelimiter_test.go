package hostinfo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeFakeCgroupFiles(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for _, name := range []string{"memory.high", "memory.max"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("max\n"), 0o644))
	}
}

func TestSliceLimiterSetLimits(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sys/fs/cgroup/lantern.slice")
	writeFakeCgroupFiles(t, dir)

	l := NewSliceLimiter(root, "lantern.slice", discard())
	require.NoError(t, l.SetLimits(6<<30, 7<<30))

	high, err := os.ReadFile(filepath.Join(dir, "memory.high"))
	require.NoError(t, err)
	require.Equal(t, "6442450944", string(high))
	max, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	require.NoError(t, err)
	require.Equal(t, "7516192768", string(max))
}

func TestSliceLimiterNestedSlicePath(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sys/fs/cgroup/prod.slice/prod-lantern.slice")
	writeFakeCgroupFiles(t, dir)

	l := NewSliceLimiter(root, "prod-lantern.slice", discard())
	require.NoError(t, l.SetLimits(1<<30, 2<<30))
	high, err := os.ReadFile(filepath.Join(dir, "memory.high"))
	require.NoError(t, err)
	require.Equal(t, "1073741824", string(high))
}

func TestSliceLimiterMissingSlice(t *testing.T) {
	root := t.TempDir()
	l := NewSliceLimiter(root, "lantern.slice", discard())
	err := l.SetLimits(1<<30, 2<<30)
	require.ErrorIs(t, err, ErrNoCgroup)
}

func TestSliceLimiterPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "sys/fs/cgroup/lantern.slice")
	writeFakeCgroupFiles(t, dir)
	require.NoError(t, os.Chmod(filepath.Join(dir, "memory.high"), 0o444))

	l := NewSliceLimiter(root, "lantern.slice", discard())
	err := l.SetLimits(1<<30, 2<<30)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNoCgroup)

	// A second failure must not panic or re-log (warnOnce); it still
	// reports the error to the caller so admission keeps falling back.
	require.Error(t, l.SetLimits(1<<30, 2<<30))
}

func TestFormatLimit(t *testing.T) {
	require.Equal(t, "max", formatLimit(0))
	require.Equal(t, "max", formatLimit(-1))
	require.Equal(t, "1073741824", formatLimit(1<<30))
}
