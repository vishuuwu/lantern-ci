package console

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// keyPrefix marks Lantern console keys so they are recognisable in a
// password manager or a leaked-secret scan.
const keyPrefix = "lk_"

// keyBytes is the key's entropy.
const keyBytes = 32

// KeyGroup is given read access (mode 0640) to the key file when it exists.
const KeyGroup = "lantern"

// KeyStore holds the console API key in a file. It is safe for concurrent
// use. The key signs session cookies, so rotating it signs everyone out.
type KeyStore struct {
	path  string
	group string
	log   *slog.Logger

	mu  sync.RWMutex
	key string
}

// KeyStoreOptions configures OpenKeyStore.
type KeyStoreOptions struct {
	// Group owns the key file with mode 0640 when it exists; otherwise the
	// file is 0600. Default KeyGroup; "-" means no group.
	Group string
}

// OpenKeyStore loads the key at path, creating it ("lk_" + 32 random bytes,
// base64url) when the file does not exist.
func OpenKeyStore(path string, opts KeyStoreOptions, logger *slog.Logger) (*KeyStore, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.Group == "" {
		opts.Group = KeyGroup
	}
	k := &KeyStore{path: path, group: opts.Group, log: logger}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		key := strings.TrimSpace(string(raw))
		if !validKey(key) {
			return nil, fmt.Errorf("console key file %s is malformed (want %s followed by %d base64url characters); delete it to create a new key", path, keyPrefix, base64.RawURLEncoding.EncodedLen(keyBytes))
		}
		k.key = key
		return k, nil
	case errors.Is(err, fs.ErrNotExist):
	default:
		return nil, fmt.Errorf("reading console key: %w", err)
	}

	key, err := newKey()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("creating console key directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		// Another process won the race; use its key.
		return OpenKeyStore(path, opts, logger)
	}
	if err != nil {
		return nil, fmt.Errorf("creating console key: %w", err)
	}
	if err := writeAndClose(f, key); err != nil {
		os.Remove(path)
		return nil, fmt.Errorf("writing console key: %w", err)
	}
	k.setMode(path)
	k.key = key
	logger.Info("created console key", "path", path)
	return k, nil
}

// Path is the key file.
func (k *KeyStore) Path() string { return k.path }

// Key returns the current key.
func (k *KeyStore) Key() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.key
}

// Rotate writes a new key and makes it current. Every session signed with
// the old key stops working.
func (k *KeyStore) Rotate() (string, error) {
	key, err := newKey()
	if err != nil {
		return "", err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.replace(key); err != nil {
		return "", fmt.Errorf("writing console key %s: %w", k.path, err)
	}
	k.key = key
	return key, nil
}

// replace writes key atomically (temporary file and rename) when the
// directory is writable, and in place otherwise: the daemon may own only
// the key file, not the directory holding it.
func (k *KeyStore) replace(key string) error {
	dir := filepath.Dir(k.path)
	tmp, err := os.CreateTemp(dir, ".console.key-*")
	if err == nil {
		name := tmp.Name()
		if err = writeAndClose(tmp, key); err == nil {
			k.setMode(name)
			if err = os.Rename(name, k.path); err == nil {
				return nil
			}
		}
		os.Remove(name)
	}
	f, ferr := os.OpenFile(k.path, os.O_WRONLY|os.O_TRUNC, 0)
	if ferr != nil {
		return errors.Join(err, ferr)
	}
	return writeAndClose(f, key)
}

// setMode applies 0640 with the key group when it exists, else 0600.
func (k *KeyStore) setMode(path string) {
	if k.group != "-" {
		if g, err := user.LookupGroup(k.group); err == nil {
			if gid, err := strconv.Atoi(g.Gid); err == nil {
				if err := os.Chown(path, -1, gid); err != nil {
					k.log.Warn("console key: cannot give the group read access; keeping mode 0600", "path", path, "group", k.group, "err", err)
				} else if err := os.Chmod(path, 0o640); err != nil {
					k.log.Warn("console key: chmod 0640", "path", path, "err", err)
				}
				return
			}
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		k.log.Warn("console key: chmod 0600", "path", path, "err", err)
	}
}

func writeAndClose(f *os.File, key string) error {
	if _, err := f.WriteString(key + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func newKey() (string, error) {
	b := make([]byte, keyBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating console key: %w", err)
	}
	return keyPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func validKey(key string) bool {
	rest, ok := strings.CutPrefix(key, keyPrefix)
	if !ok || len(rest) != base64.RawURLEncoding.EncodedLen(keyBytes) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(rest)
	return err == nil
}
