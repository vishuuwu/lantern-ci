//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
)

// dockerProxy sits between the executor under test and the host's Docker
// Engine. The executor lists, watches and sweeps every container labelled
// dev.lantern.managed=true, and reaps those of repositories it does not know.
// On a host that may also run a production lanternd that would let the test
// executor stop or remove production runners, so the proxy narrows every
// container list and event subscription to this test's containers (test
// label plus the test repository's label) and stamps the test label onto
// every container the executor creates.
type dockerProxy struct {
	socket string
	srv    *http.Server
}

// startDockerProxy serves a filtering proxy on a unix socket at path.
// scope are extra "key=value" label filters added to lists and events.
func startDockerProxy(t *testing.T, path string, scope ...string) *dockerProxy {
	t.Helper()
	upstream := upstreamDockerSocket()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", upstream)
		},
		DisableCompression: true,
	}
	rp := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1, // stream /events as it arrives
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "docker"
			pr.Out.Host = "docker"
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				t.Logf("docker proxy: %s %s: %v", r.Method, r.URL.Path, err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	labels := append([]string{testLabel + "=1"}, scope...)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/containers/json") || strings.HasSuffix(p, "/events"):
			if err := scopeFilters(r, labels); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/containers/create"):
			if err := labelCreate(r); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		rp.ServeHTTP(w, r)
	})
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("docker proxy: listen %s: %v", path, err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	p := &dockerProxy{socket: path, srv: srv}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx) // open /events streams make this time out; Close below ends them
		_ = srv.Close()
		tr.CloseIdleConnections()
	})
	return p
}

func (p *dockerProxy) host() string { return "unix://" + p.socket }

func upstreamDockerSocket() string {
	h := os.Getenv("DOCKER_HOST")
	if h == "" {
		h = client.DefaultDockerHost
	}
	return strings.TrimPrefix(h, "unix://")
}

// scopeFilters ANDs the given label filters into the request's filters.
func scopeFilters(r *http.Request, labels []string) error {
	q := r.URL.Query()
	args, err := filters.FromJSON(q.Get("filters"))
	if err != nil {
		return fmt.Errorf("docker proxy: parse filters: %w", err)
	}
	for _, l := range labels {
		args.Add("label", l)
	}
	js, err := filters.ToJSON(args)
	if err != nil {
		return err
	}
	q.Set("filters", js)
	r.URL.RawQuery = q.Encode()
	return nil
}

// labelCreate adds the test label to a container create request body.
func labelCreate(r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	_ = r.Body.Close()
	var cfg map[string]any
	if err := json.Unmarshal(body, &cfg); err != nil {
		return fmt.Errorf("docker proxy: decode create body: %w", err)
	}
	labels, _ := cfg["Labels"].(map[string]any)
	if labels == nil {
		labels = map[string]any{}
	}
	labels[testLabel] = "1"
	cfg["Labels"] = labels
	out, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(out))
	r.ContentLength = int64(len(out))
	r.Header.Set("Content-Length", strconv.Itoa(len(out)))
	return nil
}
