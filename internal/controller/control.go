package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// Apply validates, defaults and stores r, then (re)starts its reconciler if
// the generation changed. Status is controller-owned and ignored on input.
func (c *Controller) Apply(ctx context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error) {
	r = c.defaulted(r)
	if err := c.validate(r); err != nil {
		return v1alpha1.Repository{}, err
	}
	name := r.Metadata.Name

	c.mu.Lock()
	rs := c.repos[name]
	if rs != nil && rs.deleting {
		c.mu.Unlock()
		return v1alpha1.Repository{}, fmt.Errorf("repository %q is being deleted: %w", name, core.ErrConflict)
	}
	c.mu.Unlock()

	r.Status = v1alpha1.RepositoryStatus{}
	prev, err := c.deps.Store.GetRepository(ctx, name)
	switch {
	case err == nil:
		r.Status = prev.Status
		r.Metadata.CreationTimestamp = prev.Metadata.CreationTimestamp
	case errors.Is(err, core.ErrNotFound):
		now := c.clk.Now()
		r.Metadata.CreationTimestamp = &now
		r.Status.Phase = v1alpha1.PhasePending
	default:
		return v1alpha1.Repository{}, fmt.Errorf("loading repository %q: %w", name, err)
	}
	isNew := err != nil

	stored, err := c.deps.Store.UpsertRepository(ctx, r)
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("storing repository %q: %w", name, err)
	}
	changed := isNew || stored.Metadata.Generation != prev.Metadata.Generation

	var ev *core.Event
	c.mu.Lock()
	if c.running {
		rs = c.repos[name]
		if rs == nil {
			rs = c.newRuntimeLocked(stored)
		} else {
			rs.repo = stored
		}
		if rs.deleting {
			c.mu.Unlock()
			return v1alpha1.Repository{}, fmt.Errorf("repository %q is being deleted: %w", name, core.ErrConflict)
		}
		ev = c.updateStatusLocked(rs, func(*v1alpha1.RepositoryStatus) {})
		if rs.cancel == nil || rs.gen != stored.Metadata.Generation {
			c.startReconcilerLocked(rs)
		}
		stored.Status = copyStatus(rs.status)
	}
	c.mu.Unlock()
	c.emit(ev)
	if changed {
		verb := "updated"
		if isNew {
			verb = "created"
		}
		c.event(name, core.EventNormal, "Applied", "repository %s (generation %d)", verb, stored.Metadata.Generation)
	}
	return stored, nil
}

// Delete suspends the repository, lets running jobs finish (up to
// DrainTimeout, then stops them), deletes the scale set, purges the cache and
// removes the stored object. Once started it runs to completion even if ctx
// is cancelled, so a repository is never left half-deleted.
func (c *Controller) Delete(ctx context.Context, name string) error {
	repo, err := c.deps.Store.GetRepository(ctx, name)
	if err != nil {
		return fmt.Errorf("deleting repository %q: %w", name, err)
	}
	c.mu.Lock()
	rs := c.repos[name]
	var done chan struct{}
	var ev *core.Event
	if rs != nil {
		if rs.deleting {
			c.mu.Unlock()
			return fmt.Errorf("repository %q is already being deleted: %w", name, core.ErrConflict)
		}
		rs.deleting = true
		ev = c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) { st.PendingJobs = 0 })
		if rs.cancel != nil {
			rs.cancel()
		}
		done = rs.done
		repo.Status = copyStatus(rs.status)
	}
	c.mu.Unlock()
	c.emit(ev)

	work := context.WithoutCancel(ctx)
	if done != nil {
		<-done // listener session closed, pump stopped
	}
	if rs != nil {
		c.drain(work, rs)
	}

	var warnings []error
	if id := repo.Status.ScaleSetID; id != 0 {
		if err := c.deleteScaleSet(work, repo, id); err != nil {
			warnings = append(warnings, err)
		}
	}
	if c.deps.Cache != nil {
		if err := c.deps.Cache.Purge(work, name); err != nil {
			warnings = append(warnings, fmt.Errorf("purging cache: %w", err))
		}
		if cl, ok := c.deps.Cache.(repoCacheLimiter); ok {
			cl.SetRepoCacheLimits(name, 0, 0) // a re-created repository starts from the defaults
		}
	}
	for _, w := range warnings {
		c.event(name, core.EventWarning, "DeleteCleanupFailed", "%v", w)
		c.log.Warn("delete cleanup", slog.String("repo", name), slog.Any("err", w))
	}

	c.statusMu.Lock()
	c.mu.Lock()
	delete(c.repos, name)
	delete(c.dirty, name)
	c.mu.Unlock()
	err = c.deps.Store.DeleteRepository(work, name)
	c.statusMu.Unlock()
	if err != nil {
		return fmt.Errorf("deleting repository %q from the store: %w", name, err)
	}
	c.m.ForgetRepo(name)
	c.event("", core.EventNormal, "RepositoryDeleted", "repository %q deleted", name)
	return nil
}

func (c *Controller) deleteScaleSet(ctx context.Context, repo v1alpha1.Repository, id int) error {
	cred, err := c.deps.Creds.Get(repo.Spec.CredentialRef)
	if err != nil {
		return fmt.Errorf("deleting scale set %d: credential %q: %w", id, repo.Spec.CredentialRef, err)
	}
	api, err := c.deps.ScaleSetFactory(repo, cred)
	if err != nil {
		return fmt.Errorf("deleting scale set %d: %w", id, err)
	}
	if err := api.DeleteRunnerScaleSet(ctx, id); err != nil {
		return fmt.Errorf("deleting scale set %d: %w", id, err)
	}
	return nil
}

// drain stops runners without a job right away (starting ones as soon as
// they are up), waits for busy ones up to DrainTimeout, then stops the rest.
func (c *Controller) drain(ctx context.Context, rs *repoRuntime) {
	stopped := map[string]bool{}
	stopIdle := func(all bool) {
		var ids []string
		c.mu.Lock()
		for id, r := range rs.runners {
			if !stopped[id] && (all || r.state == stateIdle) {
				stopped[id] = true
				ids = append(ids, id)
			}
		}
		c.mu.Unlock()
		c.stopRunners(ctx, ids)
	}
	if c.waitRunners(rs, c.set.DrainTimeout, func() { stopIdle(false) }) {
		return
	}
	c.mu.Lock()
	n := len(rs.runners)
	c.mu.Unlock()
	c.event(rs.name, core.EventWarning, "DrainTimeout", "%d runner(s) still busy after %s; stopping them", n, c.set.DrainTimeout)
	stopIdle(true)
	c.waitRunners(rs, c.set.StopGrace+30*time.Second, func() {})
}

// waitRunners waits until rs has no runners or d elapses, calling each on
// every change.
func (c *Controller) waitRunners(rs *repoRuntime, d time.Duration, each func()) bool {
	t := c.clk.NewTimer(d)
	defer t.Stop()
	for {
		each()
		c.mu.Lock()
		n, sig := len(rs.runners), rs.exitSig
		c.mu.Unlock()
		if n == 0 {
			return true
		}
		select {
		case <-sig:
		case <-rs.wake: // start completions kick; a starting runner may now be idle
		case <-t.C():
			return false
		}
	}
}

func (c *Controller) stopRunners(ctx context.Context, ids []string) {
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.deps.Executor.Stop(ctx, id, c.set.StopGrace); err != nil {
				c.log.Warn("stopping runner", slog.String("runner", id), slog.Any("err", err))
			}
		}()
	}
	wg.Wait()
}

// Get returns the stored repository with the live status overlaid.
func (c *Controller) Get(ctx context.Context, name string) (v1alpha1.Repository, error) {
	r, err := c.deps.Store.GetRepository(ctx, name)
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("repository %q: %w", name, err)
	}
	c.overlay(&r)
	return r, nil
}

func (c *Controller) List(ctx context.Context) ([]v1alpha1.Repository, error) {
	list, err := c.deps.Store.ListRepositories(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing repositories: %w", err)
	}
	for i := range list {
		c.overlay(&list[i])
	}
	return list, nil
}

func (c *Controller) overlay(r *v1alpha1.Repository) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rs := c.repos[r.Metadata.Name]; rs != nil {
		r.Status = copyStatus(rs.status)
	}
}

// Preflight re-runs preflight synchronously. If the verdict changed, the
// reconciler restarts so a fixed repository registers without waiting for
// its retry backoff.
func (c *Controller) Preflight(ctx context.Context, name string) (v1alpha1.Repository, error) {
	repo, err := c.Get(ctx, name)
	if err != nil {
		return v1alpha1.Repository{}, err
	}
	cred, err := c.deps.Creds.Get(repo.Spec.CredentialRef)
	if err != nil {
		c.recordCredentialMissing(ctx, name, repo.Spec.CredentialRef, repo.Metadata.Generation, err)
		return c.Get(ctx, name)
	}
	blocked, changed := c.runPreflight(ctx, repo, cred)
	if ctx.Err() != nil {
		return v1alpha1.Repository{}, ctx.Err()
	}
	c.mu.Lock()
	registered := false
	if rs := c.repos[name]; rs != nil {
		registered = condStatus(rs.status.Conditions, v1alpha1.CondRunnerRegistered) == v1alpha1.ConditionTrue
	}
	c.mu.Unlock()
	if changed || (!blocked && !registered && !repo.Spec.Suspend) {
		c.restartReconciler(name)
	}
	return c.Get(ctx, name)
}

// Cutover sets the repository variable to the JSON array of labels. Workflows
// opt in with e.g.
// `runs-on: ${{ vars.LANTERN_RUNNER && fromJSON(vars.LANTERN_RUNNER) || 'ubuntu-latest' }}`.
func (c *Controller) Cutover(ctx context.Context, name string) error {
	repo, gh, err := c.githubFor(ctx, name)
	if err != nil {
		return err
	}
	val, err := json.Marshal(repo.Spec.Labels)
	if err != nil {
		return fmt.Errorf("encoding labels: %w", err)
	}
	if err := gh.SetVariable(ctx, repo.Spec.Cutover.Variable, string(val)); err != nil {
		return fmt.Errorf("setting variable %s on %s: %w", repo.Spec.Cutover.Variable, repo.Spec.GitHub, err)
	}
	if err := c.mutateStatus(ctx, name, func(st *v1alpha1.RepositoryStatus) { st.CutoverActive = true }); err != nil {
		return err
	}
	c.event(name, core.EventNormal, "CutoverActivated", "set %s=%s", repo.Spec.Cutover.Variable, val)
	return nil
}

// Rollback deletes the cutover variable so workflows fall back.
func (c *Controller) Rollback(ctx context.Context, name string) error {
	repo, gh, err := c.githubFor(ctx, name)
	if err != nil {
		return err
	}
	if err := gh.DeleteVariable(ctx, repo.Spec.Cutover.Variable); err != nil && !errors.Is(err, core.ErrNotFound) {
		return fmt.Errorf("deleting variable %s on %s: %w", repo.Spec.Cutover.Variable, repo.Spec.GitHub, err)
	}
	if err := c.mutateStatus(ctx, name, func(st *v1alpha1.RepositoryStatus) { st.CutoverActive = false }); err != nil {
		return err
	}
	c.event(name, core.EventNormal, "CutoverRolledBack", "deleted %s", repo.Spec.Cutover.Variable)
	return nil
}

func (c *Controller) githubFor(ctx context.Context, name string) (v1alpha1.Repository, core.GitHub, error) {
	repo, err := c.Get(ctx, name)
	if err != nil {
		return repo, nil, err
	}
	cred, err := c.deps.Creds.Get(repo.Spec.CredentialRef)
	if err != nil {
		return repo, nil, fmt.Errorf("credential %q: %w", repo.Spec.CredentialRef, err)
	}
	gh, err := c.deps.GitHubFactory(repo, cred)
	if err != nil {
		return repo, nil, fmt.Errorf("creating GitHub client: %w", err)
	}
	return repo, gh, nil
}

func (c *Controller) PurgeCache(ctx context.Context, name string) error {
	if c.deps.Cache == nil {
		return errors.New("warm cache is disabled")
	}
	if err := c.deps.Cache.Purge(ctx, name); err != nil {
		return fmt.Errorf("purging cache of %q: %w", name, err)
	}
	c.event(name, core.EventNormal, "CachePurged", "warm cache purged")
	return nil
}

// SetCredential stores cred and restarts reconcilers that use it, so a
// rotated token takes effect (and a blocked repository recovers) at once.
func (c *Controller) SetCredential(ctx context.Context, cred core.Credential) error {
	if cred.Ref == "" {
		return errors.New("credential ref is required")
	}
	if err := c.deps.Creds.Set(cred); err != nil {
		return fmt.Errorf("storing credential %q: %w", cred.Ref, err)
	}
	c.restartUsers(cred.Ref)
	return nil
}

func (c *Controller) DeleteCredential(ctx context.Context, ref string) error {
	if err := c.deps.Creds.Delete(ref); err != nil {
		return fmt.Errorf("deleting credential %q: %w", ref, err)
	}
	c.restartUsers(ref)
	return nil
}

func (c *Controller) restartUsers(ref string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rs := range c.repos {
		if rs.repo.Spec.CredentialRef == ref {
			c.startReconcilerLocked(rs)
		}
	}
}

func (c *Controller) ListCredentials(ctx context.Context) ([]string, error) {
	refs, err := c.deps.Creds.List()
	if err != nil {
		return nil, fmt.Errorf("listing credentials: %w", err)
	}
	return refs, nil
}

// Runners lists runner records, optionally for one repository.
func (c *Controller) Runners(ctx context.Context, repoName string) ([]core.RunnerRecord, error) {
	all, err := c.deps.Store.ListRunners(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("listing runners: %w", err)
	}
	if repoName == "" {
		return all, nil
	}
	return slices.DeleteFunc(all, func(r core.RunnerRecord) bool { return r.RepoName != repoName }), nil
}

func (c *Controller) Events(ctx context.Context, repoName string, limit int) ([]core.Event, error) {
	evs, err := c.deps.Store.ListEvents(ctx, repoName, limit)
	if err != nil {
		return nil, fmt.Errorf("listing events: %w", err)
	}
	return evs, nil
}

func (c *Controller) Status(ctx context.Context) (core.SystemStatus, error) {
	st := core.SystemStatus{
		Version:    c.set.Version,
		StartedAt:  c.startedAt,
		Host:       c.set.Host,
		Budget:     c.deps.Admitter.Snapshot(),
		Breakers:   map[string]core.BreakerState{},
		Runtime:    c.set.Runtime,
		Warnings:   slices.Clone(c.set.Warnings),
		ConsoleURL: c.set.ConsoleURL,
	}
	repos, err := c.deps.Store.ListRepositories(ctx)
	if err != nil {
		return st, fmt.Errorf("listing repositories: %w", err)
	}
	for _, r := range repos {
		bs := c.deps.Breaker.State(r.Metadata.Name)
		st.Breakers[r.Metadata.Name] = bs
		if bs.Open {
			st.Warnings = append(st.Warnings, fmt.Sprintf("repository %s: circuit breaker open until %s (%s)",
				r.Metadata.Name, bs.RetryAt.Format(time.RFC3339), bs.LastReason))
		}
	}
	if c.deps.Cache != nil {
		st.Cache = c.deps.Cache.Usage()
	}
	return st, nil
}
