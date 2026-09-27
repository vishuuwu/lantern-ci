// Package credentials stores GitHub credentials encrypted at rest. Each
// credential is one file, <dir>/<ref>.cred, holding the JSON-encoded
// core.Credential sealed with AES-256-GCM. The key comes from systemd
// (LoadCredentialEncrypted=lantern-key, exposed via $CREDENTIALS_DIRECTORY)
// when available, so it is bound to the host's TPM/host key; otherwise from
// a key file created on first use.
package credentials

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	"github.com/fastcode/lantern/internal/core"
)

const (
	// SystemdKeyName is the credential name to pass to systemd's
	// LoadCredentialEncrypted= for the store key.
	SystemdKeyName = "lantern-key"

	fileSuffix = ".cred"
	keySize    = 32
	// magic versions the on-disk format.
	magic = "LNC1"
)

var refRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Options configures a Store.
type Options struct {
	// Dir holds the encrypted credential files. Created 0700 if missing.
	Dir string
	// KeyFile is used when $CREDENTIALS_DIRECTORY/lantern-key does not exist.
	// It is created with 32 random bytes (mode 0600) if absent.
	KeyFile string
}

// Store implements core.CredentialStore on the local filesystem.
type Store struct {
	dir       string
	aead      cipher.AEAD
	keySource string
	log       *slog.Logger
}

var _ core.CredentialStore = (*Store)(nil)

// New opens (creating if needed) a credential store.
func New(opts Options, logger *slog.Logger) (*Store, error) {
	if opts.Dir == "" {
		return nil, errors.New("credentials: Dir is required")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("credentials: create %s: %w", opts.Dir, err)
	}
	// MkdirAll leaves an existing directory's mode alone; tighten it.
	if err := os.Chmod(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("credentials: chmod %s: %w", opts.Dir, err)
	}
	key, src, err := loadKey(opts.KeyFile)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("credentials: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("credentials: %w", err)
	}
	logger.Debug("credential store opened", "dir", opts.Dir, "keySource", src)
	return &Store{dir: opts.Dir, aead: aead, keySource: src, log: logger}, nil
}

// String omits key material so a Store is safe to log.
func (s *Store) String() string {
	return fmt.Sprintf("credentials.Store{dir: %s, keySource: %s, key: REDACTED}", s.dir, s.keySource)
}

// GoString omits key material for %#v.
func (s *Store) GoString() string { return s.String() }

// loadKey prefers the systemd-provided key and falls back to keyFile.
func loadKey(keyFile string) ([]byte, string, error) {
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		p := filepath.Join(dir, SystemdKeyName)
		raw, err := os.ReadFile(p)
		switch {
		case err == nil:
			key, err := decodeKey(raw)
			if err != nil {
				return nil, "", fmt.Errorf("credentials: systemd credential %s: %w", SystemdKeyName, err)
			}
			return key, "systemd:" + SystemdKeyName, nil
		case !errors.Is(err, fs.ErrNotExist):
			return nil, "", fmt.Errorf("credentials: read %s: %w", p, err)
		}
	}
	if keyFile == "" {
		return nil, "", fmt.Errorf("credentials: no key: set KeyFile or provide %s via systemd LoadCredentialEncrypted=", SystemdKeyName)
	}
	raw, err := os.ReadFile(keyFile)
	if errors.Is(err, fs.ErrNotExist) {
		key, err := createKeyFile(keyFile)
		return key, "file:" + keyFile, err
	}
	if err != nil {
		return nil, "", fmt.Errorf("credentials: read key file: %w", err)
	}
	fi, err := os.Stat(keyFile)
	if err != nil {
		return nil, "", fmt.Errorf("credentials: stat key file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, "", fmt.Errorf("credentials: key file %s has mode %#o; run `chmod 600 %s`", keyFile, fi.Mode().Perm(), keyFile)
	}
	key, err := decodeKey(raw)
	if err != nil {
		return nil, "", fmt.Errorf("credentials: key file %s: %w", keyFile, err)
	}
	return key, "file:" + keyFile, nil
}

// decodeKey accepts 32 raw bytes, or 32 bytes as hex or base64 (so a key can
// be generated with `openssl rand -hex 32` and sealed with systemd-creds).
func decodeKey(raw []byte) ([]byte, error) {
	if len(raw) == keySize {
		return raw, nil
	}
	s := strings.TrimSpace(string(raw))
	if b, err := hex.DecodeString(s); err == nil && len(b) == keySize {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == keySize {
		return b, nil
	}
	return nil, fmt.Errorf("want %d bytes (raw, hex or base64), got %d bytes", keySize, len(raw))
}

func createKeyFile(path string) ([]byte, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("credentials: create key dir: %w", err)
	}
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("credentials: generate key: %w", err)
	}
	// O_EXCL: if another process created the key first, use theirs.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil, fmt.Errorf("credentials: read key file: %w", rerr)
		}
		return decodeKey(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("credentials: create key file: %w", err)
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		return nil, fmt.Errorf("credentials: write key file: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, fmt.Errorf("credentials: sync key file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("credentials: close key file: %w", err)
	}
	return key, nil
}

// ValidateRef checks a credential reference name.
func ValidateRef(ref string) error {
	if !refRe.MatchString(ref) {
		return fmt.Errorf("invalid credential ref %q: use 1-63 lowercase letters, digits and dashes, starting with a letter or digit", ref)
	}
	return nil
}

// Validate checks that a credential has the fields its type needs.
func Validate(c core.Credential) error {
	if err := ValidateRef(c.Ref); err != nil {
		return err
	}
	switch c.Type {
	case "pat":
		if strings.TrimSpace(c.Token) == "" {
			return fmt.Errorf("credential %q: a pat credential needs a token", c.Ref)
		}
		if strings.ContainsAny(c.Token, " \t\r\n") {
			return fmt.Errorf("credential %q: token contains whitespace", c.Ref)
		}
	case "app":
		if c.AppClientID == "" {
			return fmt.Errorf("credential %q: an app credential needs the App's client ID", c.Ref)
		}
		if c.InstallationID <= 0 {
			return fmt.Errorf("credential %q: an app credential needs a positive installation ID", c.Ref)
		}
		if _, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(c.PrivateKeyPEM)); err != nil {
			return fmt.Errorf("credential %q: private key is not a PEM-encoded RSA key: %w", c.Ref, err)
		}
	default:
		return fmt.Errorf("credential %q: unknown type %q (want pat or app)", c.Ref, c.Type)
	}
	return nil
}

// invalidError marks a caller mistake so the control API answers 400 with
// the message instead of a 500. The message itself is unchanged.
type invalidError struct{ error }

func (e invalidError) Unwrap() []error { return []error{e.error, core.ErrInvalid} }

func invalid(err error) error { return invalidError{err} }

// Redact returns c with secret fields replaced, for display and logs.
func Redact(c core.Credential) core.Credential {
	if c.Token != "" {
		c.Token = "REDACTED"
	}
	if c.PrivateKeyPEM != "" {
		c.PrivateKeyPEM = "REDACTED"
	}
	return c
}

func (s *Store) path(ref string) string { return filepath.Join(s.dir, ref+fileSuffix) }

// Get loads and decrypts a credential. A missing ref wraps core.ErrNotFound.
func (s *Store) Get(ref string) (core.Credential, error) {
	if err := ValidateRef(ref); err != nil {
		return core.Credential{}, invalid(err)
	}
	data, err := os.ReadFile(s.path(ref))
	if errors.Is(err, fs.ErrNotExist) {
		return core.Credential{}, fmt.Errorf("credential %q: %w", ref, core.ErrNotFound)
	}
	if err != nil {
		return core.Credential{}, fmt.Errorf("read credential %q: %w", ref, err)
	}
	plain, err := s.open(ref, data)
	if err != nil {
		return core.Credential{}, err
	}
	var c core.Credential
	if err := json.Unmarshal(plain, &c); err != nil {
		return core.Credential{}, fmt.Errorf("decode credential %q: %w", ref, err)
	}
	if c.Ref != ref {
		return core.Credential{}, fmt.Errorf("credential file %q holds ref %q", ref, c.Ref)
	}
	return c, nil
}

// Set validates, encrypts and atomically writes a credential.
func (s *Store) Set(c core.Credential) error {
	if err := Validate(c); err != nil {
		return invalid(err)
	}
	plain, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode credential %q: %w", c.Ref, err)
	}
	sealed, err := s.seal(c.Ref, plain)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.dir, s.path(c.Ref), sealed); err != nil {
		return fmt.Errorf("write credential %q: %w", c.Ref, err)
	}
	s.log.Info("credential stored", "ref", c.Ref, "type", c.Type)
	return nil
}

// Delete removes a credential. A missing ref wraps core.ErrNotFound.
func (s *Store) Delete(ref string) error {
	if err := ValidateRef(ref); err != nil {
		return invalid(err)
	}
	err := os.Remove(s.path(ref))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("credential %q: %w", ref, core.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("delete credential %q: %w", ref, err)
	}
	if err := syncDir(s.dir); err != nil {
		return fmt.Errorf("delete credential %q: %w", ref, err)
	}
	s.log.Info("credential deleted", "ref", ref)
	return nil
}

// List returns the stored refs, sorted.
func (s *Store) List() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("list credentials: %w", err)
	}
	refs := []string{}
	for _, e := range entries {
		ref, ok := strings.CutSuffix(e.Name(), fileSuffix)
		if !ok || !e.Type().IsRegular() || !refRe.MatchString(ref) {
			continue
		}
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs, nil
}

// seal encrypts plain as magic || nonce || ciphertext. The ref is bound as
// additional data, so a file renamed to another ref fails to decrypt.
func (s *Store) seal(ref string, plain []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	out := append([]byte(magic), nonce...)
	return s.aead.Seal(out, nonce, plain, []byte(ref)), nil
}

func (s *Store) open(ref string, data []byte) ([]byte, error) {
	ns := s.aead.NonceSize()
	if len(data) < len(magic)+ns || !bytes.Equal(data[:len(magic)], []byte(magic)) {
		return nil, fmt.Errorf("credential %q: unrecognised file format", ref)
	}
	nonce := data[len(magic) : len(magic)+ns]
	plain, err := s.aead.Open(nil, nonce, data[len(magic)+ns:], []byte(ref))
	if err != nil {
		return nil, fmt.Errorf("credential %q: decryption failed (wrong key, or the file was modified)", ref)
	}
	return plain, nil
}

// writeFileAtomic writes data to a temp file in dir, fsyncs it, renames it
// over path and fsyncs dir, so readers see either the old or the new file.
func writeFileAtomic(dir, path string, data []byte) error {
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
