package cache

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Subdirectories of a lease and the metadata file name. The executor mounts
// the subdirectories into the job container (see SPEC.md, data directory
// layout).
const (
	DockerDir    = "docker"    // -> /var/lib/docker
	ToolCacheDir = "toolcache" // -> /opt/hostedtoolcache
	HomeDir      = "home"      // -> /home/runner/.cache
	MetaFile     = ".lease"

	trashDir = ".trash"
)

var leaseSubdirs = []string{DockerDir, ToolCacheDir, HomeDir}

// nameRE restricts repository and lease names to a single safe path element.
// Repository resource names are DNS subdomains, which always match.
var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,252}$`)

func validName(s string) bool { return nameRE.MatchString(s) }

// leaseMeta is the on-disk .lease document.
type leaseMeta struct {
	ID       string    `json:"id"`
	Repo     string    `json:"repo"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"lastUsed"`
	InUse    bool      `json:"inUse"`
	Bytes    int64     `json:"bytes"`
}

func newLeaseID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate lease id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func readMeta(dir string) (leaseMeta, error) {
	var m leaseMeta
	b, err := os.ReadFile(filepath.Join(dir, MetaFile))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("parse %s: %w", filepath.Join(dir, MetaFile), err)
	}
	return m, nil
}

// writeMeta replaces dir/.lease atomically: a crash leaves either the old or
// the new document, never a torn one.
func writeMeta(dir string, m leaseMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode lease %s: %w", m.ID, err)
	}
	tmp, err := os.CreateTemp(dir, MetaFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("write lease %s: %w", m.ID, err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write lease %s: %w", m.ID, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write lease %s: %w", m.ID, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write lease %s: %w", m.ID, err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, MetaFile)); err != nil {
		return fmt.Errorf("write lease %s: %w", m.ID, err)
	}
	return nil
}
