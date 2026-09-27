package console

import (
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestKeyStoreCreatesAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "console.key")
	ks, err := OpenKeyStore(path, KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	key := ks.Key()
	require.True(t, strings.HasPrefix(key, "lk_"))
	require.Len(t, key, 3+43, "lk_ + 32 bytes base64url")
	require.True(t, validKey(key))

	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), fi.Mode().Perm(), "no group: 0600")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, key+"\n", string(raw))

	again, err := OpenKeyStore(path, KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	require.Equal(t, key, again.Key(), "an existing key is kept")

	other, err := OpenKeyStore(filepath.Join(t.TempDir(), "k"), KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	require.NotEqual(t, key, other.Key())
}

func TestKeyStoreRotate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.key")
	ks, err := OpenKeyStore(path, KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	old := ks.Key()
	fresh, err := ks.Rotate()
	require.NoError(t, err)
	require.NotEqual(t, old, fresh)
	require.Equal(t, fresh, ks.Key())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fresh+"\n", string(raw), "persisted")
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), fi.Mode().Perm())
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary files left")

	reopened, err := OpenKeyStore(path, KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	require.Equal(t, fresh, reopened.Key())
}

// The daemon may own the key file but not its directory (/etc/lantern is
// root:lantern 0750): rotation then rewrites the file in place.
func TestKeyStoreRotateInPlaceWhenDirIsReadOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	require.NoError(t, os.Mkdir(dir, 0o755))
	path := filepath.Join(dir, "console.key")
	ks, err := OpenKeyStore(path, KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { os.Chmod(dir, 0o755) })

	fresh, err := ks.Rotate()
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fresh+"\n", string(raw))
}

func TestKeyStoreGroupMode(t *testing.T) {
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Skip("primary group has no name")
	}
	path := filepath.Join(t.TempDir(), "console.key")
	_, err = OpenKeyStore(path, KeyStoreOptions{Group: g.Name}, nil)
	require.NoError(t, err)
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o640), fi.Mode().Perm(), "group exists: 0640")
	require.Equal(t, uint32(os.Getgid()), fi.Sys().(*syscall.Stat_t).Gid)

	path2 := filepath.Join(t.TempDir(), "console.key")
	_, err = OpenKeyStore(path2, KeyStoreOptions{Group: "no-such-group-lantern-test"}, nil)
	require.NoError(t, err)
	fi, err = os.Stat(path2)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), fi.Mode().Perm(), "missing group: 0600")
}

func TestKeyStoreRejectsMalformedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.key")
	require.NoError(t, os.WriteFile(path, []byte("hunter2\n"), 0o600))
	_, err := OpenKeyStore(path, KeyStoreOptions{Group: "-"}, nil)
	require.ErrorContains(t, err, "malformed")
}

func TestSessionSignature(t *testing.T) {
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	v := signSession("lk_a", now.Add(time.Hour))
	require.True(t, verifySession("lk_a", v, now))
	require.False(t, verifySession("lk_b", v, now), "another key")
	require.False(t, verifySession("lk_a", v, now.Add(time.Hour)), "expired")
	require.False(t, verifySession("", v, now))
	exp, sig, _ := strings.Cut(v, ".")
	later, _ := strconv.ParseInt(exp, 10, 64)
	require.False(t, verifySession("lk_a", strconv.FormatInt(later+86400, 10)+"."+sig, now), "expiry is signed")
	for _, bad := range []string{"", ".", "x.y", exp, exp + ".!!!"} {
		require.False(t, verifySession("lk_a", bad, now), bad)
	}
}

func TestRateLimiterSlidingWindow(t *testing.T) {
	l := newRateLimiter(2, time.Minute)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ok, _ := l.allow(t0)
	require.True(t, ok)
	ok, _ = l.allow(t0.Add(30 * time.Second))
	require.True(t, ok)
	ok, retry := l.allow(t0.Add(40 * time.Second))
	require.False(t, ok)
	require.Equal(t, 20*time.Second, retry)
	ok, _ = l.allow(t0.Add(time.Minute))
	require.True(t, ok, "the first attempt left the window")
}

// The embedded frontend is optional for tests; this only checks that the
// embed is well-formed, whatever the frontend currently contains.
func TestEmbeddedAssetsWalk(t *testing.T) {
	require.NoError(t, fs.WalkDir(Assets(), ".", func(string, fs.DirEntry, error) error { return nil }))
}
