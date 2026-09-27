package v1alpha1

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// Manifest is one Repository document read from a file.
type Manifest struct {
	Source string // "file.yaml#2"
	Repo   Repository
	Err    error
}

var manifestExts = []string{".yaml", ".yml", ".json"}

// ErrNoManifests is wrapped by ReadManifests when a directory holds no
// manifest files, so callers can tell an empty directory from a read error.
var ErrNoManifests = errors.New("no manifest files found")

// ReadManifests expands -f arguments (files, directories, "-" for stdin)
// into documents. Directories are read one level deep in name order.
// Per-document problems are reported in Manifest.Err so the caller can apply
// the valid ones, like kubectl; an unreadable path is a hard error.
func ReadManifests(paths []string, stdin io.Reader) ([]Manifest, error) {
	var out []Manifest
	for _, p := range paths {
		if p == "-" {
			data, err := io.ReadAll(stdin)
			if err != nil {
				return nil, fmt.Errorf("read stdin: %w", err)
			}
			out = append(out, ParseManifests("<stdin>", data)...)
			continue
		}
		files, err := expandPath(p)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			out = append(out, ParseManifests(f, data)...)
		}
	}
	return out, nil
}

func expandPath(p string) ([]string, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return []string{p}, nil
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && slices.Contains(manifestExts, strings.ToLower(filepath.Ext(e.Name()))) {
			files = append(files, filepath.Join(p, e.Name()))
		}
	}
	if len(files) == 0 {
		return nil, &noManifestsError{dir: p}
	}
	return files, nil
}

// ParseManifests splits a multi-document YAML stream and decodes each
// non-empty document strictly, so misspelled fields are reported rather
// than silently ignored.
func ParseManifests(source string, data []byte) []Manifest {
	var out []Manifest
	for i, doc := range splitYAMLDocuments(data) {
		m := Manifest{Source: fmt.Sprintf("%s#%d", source, i+1)}
		m.Repo, m.Err = decodeRepository(doc)
		out = append(out, m)
	}
	return out
}

func decodeRepository(doc []byte) (Repository, error) {
	var head struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if err := yaml.Unmarshal(doc, &head); err != nil {
		return Repository{}, fmt.Errorf("invalid YAML: %w", err)
	}
	if head.Kind != KindRepo {
		return Repository{}, fmt.Errorf("kind %q is not supported: only %s resources can be applied", head.Kind, KindRepo)
	}
	if head.APIVersion != APIVersion {
		return Repository{}, fmt.Errorf("apiVersion %q is not supported: use %s", head.APIVersion, APIVersion)
	}
	var r Repository
	if err := yaml.UnmarshalStrict(doc, &r); err != nil {
		return Repository{}, fmt.Errorf("decode %s: %w", KindRepo, err)
	}
	// Status is owned by the daemon; never send a stale copy back.
	r.Status = RepositoryStatus{}
	return r, nil
}

// splitYAMLDocuments splits on "---" separator lines and drops documents
// holding only whitespace and comments.
func splitYAMLDocuments(data []byte) [][]byte {
	var docs [][]byte
	var cur bytes.Buffer
	flush := func() {
		if hasContent(cur.Bytes()) {
			docs = append(docs, slices.Clone(cur.Bytes()))
		}
		cur.Reset()
	}
	for line := range strings.Lines(string(data)) {
		sep := strings.TrimRight(line, "\r\n")
		if sep == "---" || strings.HasPrefix(sep, "--- ") || strings.HasPrefix(sep, "---\t") {
			flush()
			continue
		}
		cur.WriteString(line)
	}
	flush()
	return docs
}

func hasContent(doc []byte) bool {
	for line := range strings.Lines(string(doc)) {
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "#") {
			return true
		}
	}
	return false
}

type noManifestsError struct{ dir string }

func (e *noManifestsError) Error() string {
	return fmt.Sprintf("%s: no %v files found", e.dir, manifestExts)
}

func (e *noManifestsError) Is(target error) bool { return target == ErrNoManifests }
