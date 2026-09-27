package credentials

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
)

func testKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func newStore(t *testing.T) (*Store, string, string) {
	t.Helper()
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	root := t.TempDir()
	dir := filepath.Join(root, "creds")
	keyFile := filepath.Join(root, "keys", "store.key")
	s, err := New(Options{Dir: dir, KeyFile: keyFile}, nil)
	require.NoError(t, err)
	return s, dir, keyFile
}

func TestRoundTripAndPermissions(t *testing.T) {
	s, dir, keyFile := newStore(t)
	pat := core.Credential{Ref: "notetaker-pat", Type: "pat", Token: "github_pat_secretvalue"}
	app := core.Credential{Ref: "org-app", Type: "app", AppClientID: "Iv1.abc", InstallationID: 99, PrivateKeyPEM: testKeyPEM(t)}
	require.NoError(t, s.Set(pat))
	require.NoError(t, s.Set(app))

	got, err := s.Get("notetaker-pat")
	require.NoError(t, err)
	require.Equal(t, pat, got)
	got, err = s.Get("org-app")
	require.NoError(t, err)
	require.Equal(t, app, got)

	// Overwrite.
	pat.Token = "github_pat_rotated"
	require.NoError(t, s.Set(pat))
	got, err = s.Get("notetaker-pat")
	require.NoError(t, err)
	require.Equal(t, "github_pat_rotated", got.Token)

	refs, err := s.List()
	require.NoError(t, err)
	require.Equal(t, []string{"notetaker-pat", "org-app"}, refs)

	mode := func(p string) os.FileMode {
		fi, err := os.Stat(p)
		require.NoError(t, err)
		return fi.Mode().Perm()
	}
	require.Equal(t, os.FileMode(0o700), mode(dir))
	require.Equal(t, os.FileMode(0o600), mode(keyFile))
	require.Equal(t, os.FileMode(0o600), mode(filepath.Join(dir, "notetaker-pat.cred")))

	// Secrets are not stored in the clear, and no temp files are left behind.
	raw, err := os.ReadFile(filepath.Join(dir, "notetaker-pat.cred"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "github_pat")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)

	require.NoError(t, s.Delete("org-app"))
	require.ErrorIs(t, s.Delete("org-app"), core.ErrNotFound)
	_, err = s.Get("org-app")
	require.ErrorIs(t, err, core.ErrNotFound)
}

func TestReopenWithSameKey(t *testing.T) {
	s, dir, keyFile := newStore(t)
	require.NoError(t, s.Set(core.Credential{Ref: "a", Type: "pat", Token: "ghp_x"}))
	s2, err := New(Options{Dir: dir, KeyFile: keyFile}, nil)
	require.NoError(t, err)
	got, err := s2.Get("a")
	require.NoError(t, err)
	require.Equal(t, "ghp_x", got.Token)
}

func TestWrongKeyFails(t *testing.T) {
	s, dir, _ := newStore(t)
	require.NoError(t, s.Set(core.Credential{Ref: "a", Type: "pat", Token: "ghp_x"}))
	other, err := New(Options{Dir: dir, KeyFile: filepath.Join(t.TempDir(), "other.key")}, nil)
	require.NoError(t, err)
	_, err = other.Get("a")
	require.ErrorContains(t, err, "decryption failed")
}

func TestRenamedFileFailsToDecrypt(t *testing.T) {
	s, dir, _ := newStore(t)
	require.NoError(t, s.Set(core.Credential{Ref: "a", Type: "pat", Token: "ghp_x"}))
	require.NoError(t, os.Rename(filepath.Join(dir, "a.cred"), filepath.Join(dir, "b.cred")))
	_, err := s.Get("b")
	require.ErrorContains(t, err, "decryption failed")
}

func TestSystemdKeyTakesPriority(t *testing.T) {
	credDir := t.TempDir()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(credDir, SystemdKeyName), []byte(hex.EncodeToString(key)+"\n"), 0o600))
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)

	root := t.TempDir()
	keyFile := filepath.Join(root, "unused.key")
	s, err := New(Options{Dir: filepath.Join(root, "c"), KeyFile: keyFile}, nil)
	require.NoError(t, err)
	require.Equal(t, "systemd:"+SystemdKeyName, s.keySource)
	_, err = os.Stat(keyFile)
	require.True(t, os.IsNotExist(err), "fallback key file must not be created")

	// Missing systemd key falls back to the key file.
	t.Setenv("CREDENTIALS_DIRECTORY", t.TempDir())
	s, err = New(Options{Dir: filepath.Join(root, "c"), KeyFile: keyFile}, nil)
	require.NoError(t, err)
	require.Equal(t, "file:"+keyFile, s.keySource)
}

func TestKeyFileChecks(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	root := t.TempDir()

	loose := filepath.Join(root, "loose.key")
	require.NoError(t, os.WriteFile(loose, make([]byte, 32), 0o644))
	_, err := New(Options{Dir: filepath.Join(root, "c"), KeyFile: loose}, nil)
	require.ErrorContains(t, err, "chmod 600")

	short := filepath.Join(root, "short.key")
	require.NoError(t, os.WriteFile(short, []byte("abc"), 0o600))
	_, err = New(Options{Dir: filepath.Join(root, "c"), KeyFile: short}, nil)
	require.Error(t, err)

	_, err = New(Options{Dir: filepath.Join(root, "c")}, nil)
	require.ErrorContains(t, err, "no key")
	_, err = New(Options{KeyFile: short}, nil)
	require.Error(t, err)
}

func TestValidate(t *testing.T) {
	keyPEM := testKeyPEM(t)
	tests := []struct {
		name string
		c    core.Credential
		ok   bool
	}{
		{"pat", core.Credential{Ref: "a", Type: "pat", Token: "ghp_x"}, true},
		{"pat without token", core.Credential{Ref: "a", Type: "pat"}, false},
		{"pat with newline", core.Credential{Ref: "a", Type: "pat", Token: "ghp_x\n"}, false},
		{"app", core.Credential{Ref: "a", Type: "app", AppClientID: "1", InstallationID: 2, PrivateKeyPEM: keyPEM}, true},
		{"app without client id", core.Credential{Ref: "a", Type: "app", InstallationID: 2, PrivateKeyPEM: keyPEM}, false},
		{"app without installation", core.Credential{Ref: "a", Type: "app", AppClientID: "1", PrivateKeyPEM: keyPEM}, false},
		{"app with bad pem", core.Credential{Ref: "a", Type: "app", AppClientID: "1", InstallationID: 2, PrivateKeyPEM: "nope"}, false},
		{"unknown type", core.Credential{Ref: "a", Type: "ssh", Token: "x"}, false},
		{"uppercase ref", core.Credential{Ref: "Abc", Type: "pat", Token: "x"}, false},
		{"leading dash", core.Credential{Ref: "-a", Type: "pat", Token: "x"}, false},
		{"path traversal", core.Credential{Ref: "../a", Type: "pat", Token: "x"}, false},
		{"too long", core.Credential{Ref: strings.Repeat("a", 64), Type: "pat", Token: "x"}, false},
		{"max length", core.Credential{Ref: strings.Repeat("a", 63), Type: "pat", Token: "x"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(tt.c)
			if tt.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestSetRejectsInvalidAndGetRejectsBadRef(t *testing.T) {
	s, _, _ := newStore(t)
	// Caller mistakes wrap core.ErrInvalid so the API maps them to 400, not 500.
	err := s.Set(core.Credential{Ref: "a", Type: "pat"})
	require.ErrorIs(t, err, core.ErrInvalid)
	require.ErrorIs(t, s.Set(core.Credential{Ref: "a", Type: "app", AppClientID: "Iv1", InstallationID: 1, PrivateKeyPEM: "not a key"}), core.ErrInvalid)
	_, err = s.Get("../../etc/passwd")
	require.ErrorIs(t, err, core.ErrInvalid)
	require.ErrorIs(t, s.Delete("UPPER"), core.ErrInvalid)
	require.NotErrorIs(t, s.Delete("missing"), core.ErrInvalid)
}

func TestListIgnoresForeignFiles(t *testing.T) {
	s, dir, _ := newStore(t)
	require.NoError(t, s.Set(core.Credential{Ref: "a", Type: "pat", Token: "ghp_x"}))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Bad.cred"), nil, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub.cred"), 0o700))
	refs, err := s.List()
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, refs)
}

func TestRedaction(t *testing.T) {
	s, _, _ := newStore(t)
	for _, out := range []string{fmt.Sprint(s), fmt.Sprintf("%v", s), fmt.Sprintf("%+v", s), fmt.Sprintf("%#v", s)} {
		require.Contains(t, out, "REDACTED")
		require.NotContains(t, out, "aead")
	}
	r := Redact(core.Credential{Ref: "a", Type: "app", Token: "ghp_secret", AppClientID: "Iv1", InstallationID: 3, PrivateKeyPEM: "-----BEGIN"})
	require.Equal(t, core.Credential{Ref: "a", Type: "app", Token: "REDACTED", AppClientID: "Iv1", InstallationID: 3, PrivateKeyPEM: "REDACTED"}, r)
	require.Equal(t, core.Credential{Ref: "a", Type: "pat"}, Redact(core.Credential{Ref: "a", Type: "pat"}))
}
