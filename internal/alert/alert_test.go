package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// slackServer records posted texts; when gate is non-nil each request waits on it.
type slackServer struct {
	*httptest.Server
	mu       sync.Mutex
	texts    []string
	received chan string
	gate     chan struct{}
	status   int
}

func newSlack(t *testing.T) *slackServer {
	s := &slackServer{received: make(chan string, 100), status: http.StatusOK}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Text string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.received <- body.Text
		if s.gate != nil {
			select {
			case <-s.gate:
			case <-r.Context().Done():
				return
			}
		}
		s.mu.Lock()
		s.texts = append(s.texts, body.Text)
		status := s.status
		s.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "invalid_payload")
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *slackServer) Texts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.texts...)
}

// webhookFile writes the server URL plus a secret path to a file.
func webhookFile(t *testing.T, base string) (path, url string) {
	url = base + "/services/T000/B000/SECRETTOKEN"
	path = filepath.Join(t.TempDir(), "webhook")
	require.NoError(t, os.WriteFile(path, []byte(url+"\n"), 0o600))
	return path, url
}

func TestSlackDelivery(t *testing.T) {
	srv := newSlack(t)
	file, _ := webhookFile(t, srv.URL)
	log, logs := newLogger()
	a := New(config.ResolvedAlerts{SlackWebhookFile: file, MinInterval: time.Minute}, Options{HTTPClient: srv.Client()}, log)

	a.Alert(context.Background(), core.Alert{Key: "k", Severity: "critical", RepoName: "web", Title: "Breaker <open>", Text: "3 infra failures & counting"})
	require.NoError(t, a.Close())

	require.Equal(t, []string{"*[CRITICAL] Breaker &lt;open&gt;*\nrepository: `web`\n3 infra failures &amp; counting"}, srv.Texts())
	require.Contains(t, logs.String(), "level=ERROR")
	require.Contains(t, logs.String(), `msg="alert: Breaker <open>"`)
}

func TestSlackErrorsNeverLeakURL(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*slackServer)
		wantLog string
	}{
		{name: "http error", setup: func(s *slackServer) { s.status = http.StatusForbidden }, wantLog: "HTTP 403: invalid_payload"},
		{name: "connection refused", setup: func(s *slackServer) { s.Close() }, wantLog: "post webhook"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newSlack(t)
			file, url := webhookFile(t, srv.URL)
			tt.setup(srv)
			log, logs := newLogger()
			a := New(config.ResolvedAlerts{SlackWebhookFile: file}, Options{HTTPClient: srv.Client()}, log)
			a.Alert(context.Background(), core.Alert{Title: "t"})
			require.NoError(t, a.Close())
			require.Contains(t, logs.String(), tt.wantLog)
			require.NotContains(t, logs.String(), "SECRETTOKEN")
			require.NotContains(t, logs.String(), url)
		})
	}
}

func TestSlackWebhookFileProblems(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, []byte("\n"), 0o600))
	bad := filepath.Join(t.TempDir(), "bad")
	require.NoError(t, os.WriteFile(bad, []byte("http://[::1:SECRETTOKEN\n"), 0o600))

	for file, want := range map[string]string{
		filepath.Join(t.TempDir(), "missing"): "read webhook file",
		empty:                                 "is empty",
		bad:                                   "invalid webhook URL",
	} {
		log, logs := newLogger()
		a := New(config.ResolvedAlerts{SlackWebhookFile: file}, Options{}, log)
		a.Alert(context.Background(), core.Alert{Title: "t"})
		require.NoError(t, a.Close())
		require.Contains(t, logs.String(), want)
		require.NotContains(t, logs.String(), "SECRETTOKEN")
	}
}

func TestDedup(t *testing.T) {
	srv := newSlack(t)
	file, _ := webhookFile(t, srv.URL)
	clk := &fakeClock{t: time.Date(2026, 9, 27, 0, 0, 0, 0, time.UTC)}
	log, logs := newLogger()
	a := New(config.ResolvedAlerts{SlackWebhookFile: file, MinInterval: 30 * time.Minute}, Options{HTTPClient: srv.Client(), Now: clk.Now}, log)

	send := func(key, title string) {
		a.Alert(context.Background(), core.Alert{Key: key, Severity: "warning", Title: title})
	}
	send("a", "a1")
	send("a", "a2") // suppressed
	send("b", "b1") // different key
	send("", "n1")  // no key: never deduplicated
	send("", "n2")
	clk.Advance(29 * time.Minute)
	send("a", "a3") // still suppressed
	clk.Advance(time.Minute)
	send("a", "a4") // interval elapsed
	require.NoError(t, a.Close())

	require.Equal(t, []string{"*[WARNING] a1*", "*[WARNING] b1*", "*[WARNING] n1*", "*[WARNING] n2*", "*[WARNING] a4*"}, srv.Texts())
	require.Contains(t, logs.String(), "alert suppressed (duplicate): a2")
}

func TestDedupMapIsBounded(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	log, _ := newLogger()
	a := New(config.ResolvedAlerts{MinInterval: time.Minute}, Options{Now: clk.Now}, log)
	defer a.Close()
	for i := range 1000 {
		a.Alert(context.Background(), core.Alert{Key: string(rune('a'+i%26)) + time.Duration(i).String(), Title: "t"})
		clk.Advance(time.Second)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	require.Less(t, len(a.last), 256+61)
}

func TestCommand(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.json")
	script := filepath.Join(dir, "notify.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ncat > "+out+"\n"), 0o755))

	clk := &fakeClock{t: time.Date(2026, 9, 27, 1, 2, 3, 0, time.UTC)}
	log, _ := newLogger()
	a := New(config.ResolvedAlerts{Command: script}, Options{Now: clk.Now}, log)
	a.Alert(context.Background(), core.Alert{Key: "k", Severity: "info", RepoName: "r", Title: "hello", Text: "world"})
	require.NoError(t, a.Close())

	b, err := os.ReadFile(out)
	require.NoError(t, err)
	require.JSONEq(t, `{"key":"k","severity":"info","repo":"r","title":"hello","text":"world","time":"2026-09-27T01:02:03Z"}`, string(b))
}

func TestCommandFailures(t *testing.T) {
	dir := t.TempDir()
	failing := filepath.Join(dir, "fail.sh")
	require.NoError(t, os.WriteFile(failing, []byte("#!/bin/sh\necho boom >&2\nexit 3\n"), 0o755))
	slow := filepath.Join(dir, "slow.sh")
	require.NoError(t, os.WriteFile(slow, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))

	tests := []struct {
		command, want string
	}{
		{failing, "exit status 3: boom"},
		{slow, "deadline exceeded"},
		{filepath.Join(dir, "missing"), "no such file"},
	}
	for _, tt := range tests {
		log, logs := newLogger()
		a := New(config.ResolvedAlerts{Command: tt.command}, Options{DeliveryTimeout: 200 * time.Millisecond}, log)
		start := time.Now()
		a.Alert(context.Background(), core.Alert{Title: "t"})
		require.NoError(t, a.Close())
		require.Less(t, time.Since(start), 5*time.Second)
		require.Contains(t, logs.String(), "alert command failed")
		require.Contains(t, logs.String(), tt.want)
	}
}

func TestQueueDropsOldestAndNeverBlocks(t *testing.T) {
	srv := newSlack(t)
	srv.gate = make(chan struct{})
	file, _ := webhookFile(t, srv.URL)
	log, _ := newLogger()
	a := New(config.ResolvedAlerts{SlackWebhookFile: file}, Options{HTTPClient: srv.Client(), QueueSize: 2}, log)

	a.Alert(context.Background(), core.Alert{Title: "1"})
	require.Equal(t, "*[INFO] 1*", <-srv.received) // worker is now stuck on #1

	start := time.Now()
	for _, title := range []string{"2", "3", "4", "5"} {
		a.Alert(context.Background(), core.Alert{Title: title})
	}
	require.Less(t, time.Since(start), time.Second, "Alert must not block on a stuck webhook")
	require.Equal(t, uint64(2), a.Dropped())

	close(srv.gate)
	require.NoError(t, a.Close())
	require.Equal(t, []string{"*[INFO] 1*", "*[INFO] 4*", "*[INFO] 5*"}, srv.Texts())
}

func TestCloseTimeout(t *testing.T) {
	srv := newSlack(t)
	srv.gate = make(chan struct{}) // never opened: the webhook hangs
	file, _ := webhookFile(t, srv.URL)
	log, _ := newLogger()
	a := New(config.ResolvedAlerts{SlackWebhookFile: file}, Options{HTTPClient: srv.Client(), CloseTimeout: 100 * time.Millisecond}, log)

	a.Alert(context.Background(), core.Alert{Title: "1"})
	<-srv.received
	a.Alert(context.Background(), core.Alert{Title: "2"})

	start := time.Now()
	err := a.Close()
	require.ErrorContains(t, err, "close timed out after 100ms; 1 queued alert(s) abandoned")
	require.Less(t, time.Since(start), 5*time.Second)
	require.NoError(t, a.Close(), "second Close is a no-op")
}

func TestAlertAfterCloseOnlyLogs(t *testing.T) {
	srv := newSlack(t)
	file, _ := webhookFile(t, srv.URL)
	log, logs := newLogger()
	a := New(config.ResolvedAlerts{SlackWebhookFile: file}, Options{HTTPClient: srv.Client()}, log)
	require.NoError(t, a.Close())
	a.Alert(context.Background(), core.Alert{Title: "late"})
	require.Contains(t, logs.String(), "alert: late")
	require.Empty(t, srv.Texts())
}

func TestLogOnlyWithoutSinks(t *testing.T) {
	log, logs := newLogger()
	a := New(config.ResolvedAlerts{}, Options{}, log)
	a.Alert(context.Background(), core.Alert{Severity: "warning", RepoName: "r", Title: "disk low", Text: "91%"})
	a.mu.Lock()
	require.Empty(t, a.queue)
	a.mu.Unlock()
	require.NoError(t, a.Close())
	require.Contains(t, logs.String(), `level=WARN msg="alert: disk low"`)
	require.Contains(t, logs.String(), "repo=r")
}
