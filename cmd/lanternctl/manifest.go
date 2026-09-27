package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/fastcode/lantern/api/v1alpha1"
)

// manifest is one Repository document read from a file.
type manifest struct {
	source string // "file.yaml#2"
	repo   v1alpha1.Repository
	err    error
}

var manifestExts = []string{".yaml", ".yml", ".json"}

// readManifests expands -f arguments (files, directories, "-" for stdin)
// into documents. Directories are read one level deep in name order.
// Per-document problems are reported in manifest.err so the caller can apply
// the valid ones, like kubectl; an unreadable path is a hard error.
func readManifests(paths []string, stdin io.Reader) ([]manifest, error) {
	var out []manifest
	for _, p := range paths {
		if p == "-" {
			data, err := io.ReadAll(stdin)
			if err != nil {
				return nil, fmt.Errorf("read stdin: %w", err)
			}
			out = append(out, parseManifests("<stdin>", data)...)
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
			out = append(out, parseManifests(f, data)...)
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
		return nil, fmt.Errorf("%s: no %v files found", p, manifestExts)
	}
	return files, nil
}

// parseManifests splits a multi-document YAML stream and decodes each
// non-empty document strictly, so misspelled fields are reported rather
// than silently ignored.
func parseManifests(source string, data []byte) []manifest {
	var out []manifest
	for i, doc := range splitYAMLDocuments(data) {
		m := manifest{source: fmt.Sprintf("%s#%d", source, i+1)}
		m.repo, m.err = decodeRepository(doc)
		out = append(out, m)
	}
	return out
}

func decodeRepository(doc []byte) (v1alpha1.Repository, error) {
	var head struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if err := yaml.Unmarshal(doc, &head); err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("invalid YAML: %w", err)
	}
	if head.Kind != v1alpha1.KindRepo {
		return v1alpha1.Repository{}, fmt.Errorf("kind %q is not supported: only %s resources can be applied", head.Kind, v1alpha1.KindRepo)
	}
	if head.APIVersion != v1alpha1.APIVersion {
		return v1alpha1.Repository{}, fmt.Errorf("apiVersion %q is not supported: use %s", head.APIVersion, v1alpha1.APIVersion)
	}
	var r v1alpha1.Repository
	if err := yaml.UnmarshalStrict(doc, &r); err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("decode %s: %w", v1alpha1.KindRepo, err)
	}
	// Status is owned by the daemon; never send a stale copy back.
	r.Status = v1alpha1.RepositoryStatus{}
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
