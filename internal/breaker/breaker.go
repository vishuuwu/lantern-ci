// Package breaker implements per-repository circuit breakers for
// infrastructure failures (a runner that never booted, ENOSPC, image pull
// errors). Job failures never reach it.
//
// A breaker opens after Threshold consecutive failures and blocks the repo
// for the current backoff step. When the step expires it is half-open: new
// runners are allowed again, the first success closes it and resets the
// escalation, and the first failure re-opens it at the next, longer step.
package breaker

import (
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

var defaultBackoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// Options holds optional dependencies.
type Options struct {
	// Now defaults to time.Now.
	Now func() time.Time
	// Registerer receives the lantern_breaker_open gauge when set.
	Registerer prometheus.Registerer
}

// Breaker implements core.Breaker. It is safe for concurrent use.
type Breaker struct {
	threshold int
	backoff   []time.Duration
	now       func() time.Time
	log       *slog.Logger
	openGauge *prometheus.GaugeVec

	mu    sync.Mutex
	repos map[string]*core.BreakerState
}

var _ core.Breaker = (*Breaker)(nil)

// New builds a Breaker. Zero config values fall back to the documented
// defaults (threshold 3, backoff 1m, 5m, 15m, 60m).
func New(cfg config.ResolvedBreaker, opts Options, logger *slog.Logger) (*Breaker, error) {
	b := &Breaker{
		threshold: cfg.Threshold,
		backoff:   cfg.Backoff,
		now:       opts.Now,
		log:       logger,
		repos:     make(map[string]*core.BreakerState),
		openGauge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "lantern",
			Name:      "breaker_open",
			Help:      "1 while the repository's infrastructure circuit breaker is open or half-open.",
		}, []string{"repo"}),
	}
	if b.threshold <= 0 {
		b.threshold = 3
	}
	if len(b.backoff) == 0 {
		b.backoff = defaultBackoff
	}
	if b.now == nil {
		b.now = time.Now
	}
	if opts.Registerer != nil {
		if err := opts.Registerer.Register(b.openGauge); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// Allow reports whether runners may start for repo. While open it returns the
// time the breaker becomes half-open.
func (b *Breaker) Allow(repoName string) (bool, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.repos[repoName]
	if s == nil || !s.Open {
		return true, time.Time{}
	}
	return !b.now().Before(s.RetryAt), s.RetryAt
}

// RecordSuccess notes a runner that finished without an infra failure.
func (b *Breaker) RecordSuccess(repoName string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.repos[repoName]
	if s == nil {
		return
	}
	if s.Open {
		// A runner started before the breaker opened may still succeed;
		// only a success after the backoff (half-open) proves recovery.
		if b.now().Before(s.RetryAt) {
			return
		}
		b.log.Info("circuit breaker closed", "repo", repoName, "openedCount", s.OpenedCount)
		b.openGauge.WithLabelValues(repoName).Set(0)
	}
	s.Open = false
	s.Failures = 0
	s.OpenedCount = 0
	s.RetryAt = time.Time{}
}

// RecordFailure counts an infra failure and reports whether it opened (or
// re-opened) the breaker.
func (b *Breaker) RecordFailure(repoName, reason string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.repos[repoName]
	if s == nil {
		s = &core.BreakerState{}
		b.repos[repoName] = s
	}
	now := b.now()
	s.Failures++
	s.LastReason = reason

	switch {
	case s.Open && now.Before(s.RetryAt):
		// Stragglers from before the breaker opened don't escalate it.
		return false
	case !s.Open && s.Failures < b.threshold:
		return false
	}
	step := b.backoff[min(s.OpenedCount, len(b.backoff)-1)]
	s.Open = true
	s.OpenedCount++
	s.RetryAt = now.Add(step)
	b.openGauge.WithLabelValues(repoName).Set(1)
	b.log.Warn("circuit breaker opened", "repo", repoName, "reason", reason,
		"failures", s.Failures, "openedCount", s.OpenedCount, "retryAt", s.RetryAt)
	return true
}

// State returns a copy of repo's breaker state (zero value if never failed).
func (b *Breaker) State(repoName string) core.BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.repos[repoName]; s != nil {
		return *s
	}
	return core.BreakerState{}
}

// Reset forgets repo's state, closing its breaker. Use it when a repository
// is deleted or an operator has fixed the cause and wants an immediate retry.
func (b *Breaker) Reset(repoName string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.repos, repoName)
	b.openGauge.DeleteLabelValues(repoName)
}
