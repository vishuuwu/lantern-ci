package hostinfo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSliceIOPressure(t *testing.T) {
	write := func(t *testing.T, root, content string) {
		t.Helper()
		dir := filepath.Join(root, "sys/fs/cgroup/lantern.slice")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "io.pressure"), []byte(content), 0o644))
	}

	t.Run("reads the slice's avg60, not avg10", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "some avg10=1.00 avg60=35.50 avg300=78.35 total=3057768806\nfull avg10=1.28 avg60=25.28 avg300=57.29 total=1\n")
		v, err := New(Options{Root: root, Slice: "lantern.slice"}, discard()).SliceIOPressure()
		require.NoError(t, err)
		require.Equal(t, 35.5, v)
	})

	t.Run("no slice configured", func(t *testing.T) {
		_, err := New(Options{Root: t.TempDir()}, discard()).SliceIOPressure()
		require.ErrorIs(t, err, ErrNoCgroup)
	})

	t.Run("cgroup has no io.pressure file", func(t *testing.T) {
		_, err := New(Options{Root: t.TempDir(), Slice: "lantern.slice"}, discard()).SliceIOPressure()
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("malformed avg60", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "some avg10=1.00 avg60=oops\n")
		_, err := New(Options{Root: root, Slice: "lantern.slice"}, discard()).SliceIOPressure()
		require.ErrorContains(t, err, "parse slice lantern.slice io pressure")
	})
}
