// Package alert delivers operator notifications. Every alert is logged; when
// configured it is also posted to a Slack incoming webhook and/or piped as
// JSON to a command. Delivery is asynchronous through a bounded queue, so
// callers never block on a slow webhook, and alerts with the same key are
// sent at most once per MinInterval.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

// Options holds optional dependencies and tunables; zero values use defaults.
type Options struct {
	// HTTPClient posts to Slack. Default: a client with a 10s timeout.
	HTTPClient *http.Client
	// Now defaults to time.Now.
	Now func() time.Time
	// QueueSize bounds undelivered alerts; the oldest is dropped when full. Default 64.
	QueueSize int
	// DeliveryTimeout bounds each Slack post and command run. Default 10s.
	DeliveryTimeout time.Duration
	// CloseTimeout bounds how long Close waits for the queue to drain. Default 10s.
	CloseTimeout time.Duration
}

// Alerter implements core.Alerter.
type Alerter struct {
	cfg    config.ResolvedAlerts
	opts   Options
	log    *slog.Logger
	wake   chan struct{}
	done   chan struct{} // closed when the worker exits
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	queue   []payload
	last    map[string]time.Time // dedup: key -> last accepted
	dropped uint64
	closed  bool
}

var _ core.Alerter = (*Alerter)(nil)

// payload is the JSON document piped to the alert command.
type payload struct {
	Key      string    `json:"key,omitempty"`
	Severity string    `json:"severity"`
	Repo     string    `json:"repo,omitempty"`
	Title    string    `json:"title"`
	Text     string    `json:"text,omitempty"`
	Time     time.Time `json:"time"`
}

// New starts an Alerter. Call Close to flush it.
func New(cfg config.ResolvedAlerts, opts Options, logger *slog.Logger) *Alerter {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = 64
	}
	if opts.DeliveryTimeout <= 0 {
		opts.DeliveryTimeout = 10 * time.Second
	}
	if opts.CloseTimeout <= 0 {
		opts.CloseTimeout = 10 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &Alerter{
		cfg:    cfg,
		opts:   opts,
		log:    logger,
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
		last:   make(map[string]time.Time),
	}
	go a.worker()
	return a
}

// Alert logs al and queues it for delivery. It never blocks. ctx is unused
// because delivery outlives the caller.
func (a *Alerter) Alert(_ context.Context, al core.Alert) {
	now := a.opts.Now()
	attrs := []any{"key", al.Key, "severity", al.Severity, "repo", al.RepoName, "text", al.Text}

	a.mu.Lock()
	defer a.mu.Unlock()
	if al.Key != "" {
		if at, ok := a.last[al.Key]; ok && now.Sub(at) < a.cfg.MinInterval {
			a.log.Debug("alert suppressed (duplicate): "+al.Title, attrs...)
			return
		}
		a.last[al.Key] = now
		a.pruneLocked(now)
	}
	a.log.Log(context.Background(), level(al.Severity), "alert: "+al.Title, attrs...)

	if a.closed || !a.hasSinks() {
		return
	}
	if len(a.queue) >= a.opts.QueueSize {
		a.queue = a.queue[1:]
		a.dropped++
		a.log.Warn("alert queue full; dropped oldest alert", "dropped", a.dropped)
	}
	a.queue = append(a.queue, payload{Key: al.Key, Severity: al.Severity, Repo: al.RepoName, Title: al.Title, Text: al.Text, Time: now})
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Dropped reports how many alerts were discarded because the queue was full.
func (a *Alerter) Dropped() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dropped
}

// Close stops accepting deliveries and waits up to CloseTimeout for queued
// alerts to be sent. Undelivered alerts are abandoned with an error.
func (a *Alerter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		<-a.done
		return nil
	}
	a.closed = true
	a.mu.Unlock()
	close(a.wake)

	timer := time.NewTimer(a.opts.CloseTimeout)
	defer timer.Stop()
	select {
	case <-a.done:
		a.cancel()
		return nil
	case <-timer.C:
	}
	a.cancel() // aborts the in-flight delivery
	<-a.done
	a.mu.Lock()
	defer a.mu.Unlock()
	return fmt.Errorf("alert: close timed out after %s; %d queued alert(s) abandoned", a.opts.CloseTimeout, len(a.queue))
}

func (a *Alerter) hasSinks() bool {
	return a.cfg.SlackWebhookFile != "" || a.cfg.Command != ""
}

// pruneLocked bounds the dedup map by forgetting expired keys.
func (a *Alerter) pruneLocked(now time.Time) {
	if len(a.last) < 256 {
		return
	}
	for k, at := range a.last {
		if now.Sub(at) >= a.cfg.MinInterval {
			delete(a.last, k)
		}
	}
}

func (a *Alerter) worker() {
	defer close(a.done)
	for {
		_, open := <-a.wake
		for a.ctx.Err() == nil {
			p, ok := a.pop()
			if !ok {
				break
			}
			a.deliver(p)
		}
		if a.ctx.Err() != nil {
			return
		}
		if !open {
			return
		}
	}
}

func (a *Alerter) pop() (payload, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.queue) == 0 {
		return payload{}, false
	}
	p := a.queue[0]
	a.queue = a.queue[1:]
	return p, true
}

func (a *Alerter) deliver(p payload) {
	if a.cfg.SlackWebhookFile != "" {
		if err := a.postSlack(p); err != nil {
			a.log.Error("slack alert failed", "key", p.Key, "err", err)
		}
	}
	if a.cfg.Command != "" {
		if err := a.runCommand(p); err != nil {
			a.log.Error("alert command failed", "key", p.Key, "command", a.cfg.Command, "err", err)
		}
	}
}

func (a *Alerter) postSlack(p payload) error {
	raw, err := os.ReadFile(a.cfg.SlackWebhookFile)
	if err != nil {
		return fmt.Errorf("read webhook file: %w", err)
	}
	webhook := strings.TrimSpace(string(raw))
	if webhook == "" {
		return fmt.Errorf("webhook file %s is empty", a.cfg.SlackWebhookFile)
	}
	body, err := json.Marshal(map[string]string{"text": slackText(p)})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(a.ctx, a.opts.DeliveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid webhook URL") // the parse error would echo the secret URL
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.opts.HTTPClient.Do(req)
	if err != nil {
		// *url.Error embeds the full URL, which is the secret; keep only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("post webhook: %w", err)
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("post webhook: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (a *Alerter) runCommand(p payload) error {
	in, err := json.Marshal(p)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(a.ctx, a.opts.DeliveryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.cfg.Command)
	cmd.Stdin = bytes.NewReader(in)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = time.Second // don't hang on grandchildren holding the pipes
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("%w (%v)", err, ctx.Err())
		}
		return fmt.Errorf("%w: %s", err, truncate(strings.TrimSpace(out.String()), 512))
	}
	return nil
}

// slackText renders mrkdwn, escaping the three characters Slack reserves.
func slackText(p payload) string {
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	var b strings.Builder
	fmt.Fprintf(&b, "*[%s] %s*", strings.ToUpper(orDefault(p.Severity, "info")), esc(p.Title))
	if p.Repo != "" {
		fmt.Fprintf(&b, "\nrepository: `%s`", esc(p.Repo))
	}
	if p.Text != "" {
		b.WriteString("\n" + esc(p.Text))
	}
	return b.String()
}

func level(severity string) slog.Level {
	switch severity {
	case "critical":
		return slog.LevelError
	case "warning":
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
