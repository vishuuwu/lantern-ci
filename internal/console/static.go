package console

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// static serves the frontend. Paths without a matching file fall back to
// index.html so client-side routes (/repos/app) survive a reload; paths
// that look like files (have an extension) 404 instead, so a missing
// script is not answered with HTML.
func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.assets == nil {
		http.Error(w, "the console frontend is not available", http.StatusNotFound)
		return
	}
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" || name == "index.html" {
		s.serveFile(w, r, "index.html")
		return
	}
	if fi, err := fs.Stat(s.assets, name); err == nil && !fi.IsDir() {
		s.serveFile(w, r, name)
		return
	}
	if path.Ext(name) != "" {
		http.NotFound(w, r)
		return
	}
	s.serveFile(w, r, "index.html")
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	b, err := fs.ReadFile(s.assets, name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "the console frontend is not available", http.StatusNotFound)
			return
		}
		http.Error(w, "reading "+name, http.StatusInternalServerError)
		return
	}
	// No build step means no content hashes in file names, so the browser
	// must revalidate; with the ETag ServeContent answers 304 when unchanged.
	sum := sha256.Sum256(b)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:12])+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
}
