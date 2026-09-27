//go:build integration && root

package fsquota

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestXFSQuotaEnforced exercises the real syscalls. It needs root and a
// directory on an XFS filesystem mounted with prjquota:
//
//	LANTERN_TEST_XFS_ROOT=/var/lib/lantern/test go test -tags 'integration root' ./internal/fsquota/
func TestXFSQuotaEnforced(t *testing.T) {
	base := os.Getenv("LANTERN_TEST_XFS_ROOT")
	if base == "" {
		t.Skip("LANTERN_TEST_XFS_ROOT not set")
	}
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	root, err := os.MkdirTemp(base, "fsquota-test-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(root) })

	q, err := NewXFS(root, nil)
	require.NoError(t, err)

	dir := filepath.Join(root, "job")
	require.NoError(t, os.Mkdir(dir, 0o755))
	const limit = 4 << 20
	require.NoError(t, q.Set(dir, limit))
	t.Cleanup(func() { _ = q.Clear(dir) })

	// Files created after Set inherit the project via PROJINHERIT.
	f, err := os.Create(filepath.Join(dir, "sub-file"))
	require.NoError(t, err)
	chunk := make([]byte, 1<<20)
	var werr error
	for i := 0; i < 8 && werr == nil; i++ {
		_, werr = f.Write(chunk)
		if werr == nil {
			werr = f.Sync()
		}
	}
	f.Close()
	require.Error(t, werr, "writes beyond the quota must fail")
	require.True(t, errors.Is(werr, syscall.EDQUOT) || errors.Is(werr, syscall.ENOSPC), "got %v", werr)

	used, err := q.Usage(dir)
	require.NoError(t, err)
	require.Greater(t, used, int64(0))
	require.LessOrEqual(t, used, int64(limit))

	require.NoError(t, os.RemoveAll(dir))
	require.NoError(t, q.Clear(dir))
}
