package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// errBlocked means preflight (or configuration) prevents registration; the
// reconciler retries on a slower schedule than for transient errors.
type errBlocked struct{ reason string }

func (e errBlocked) Error() string { return "blocked: " + e.reason }

// reconcileLoop runs reconcileOnce until ctx ends, backing off between
// failures. reconcileOnce only returns early on error, so this never spins.
func (c *Controller) reconcileLoop(ctx context.Context, rs *repoRuntime) {
	transient := backoff{min: 2 * time.Second, max: 5 * time.Minute}
	blocked := backoff{min: 30 * time.Second, max: 15 * time.Minute}
	log := c.log.With(slog.String("repo", rs.name))
	for {
		started := c.clk.Now()
		err := c.reconcileOnce(ctx, rs)
		if ctx.Err() != nil {
			return
		}
		if c.clk.Now().Sub(started) >= stableRun {
			transient.reset()
			blocked.reset()
		}
		var d time.Duration
		var be errBlocked
		if errors.As(err, &be) {
			d = blocked.next()
			transient.reset()
			log.Info("repository blocked; will re-check", slog.String("reason", be.reason), slog.Duration("retryIn", d))
		} else {
			d = transient.next()
			log.Warn("reconcile failed", slog.Any("err", err), slog.Duration("retryIn", d))
		}
		if !sleep(ctx, c.clk, d) {
			return
		}
	}
}

// reconcileOnce performs one full pass and then serves the listener until
// ctx ends or the listener gives up. It returns nil only when ctx ended.
func (c *Controller) reconcileOnce(ctx context.Context, rs *repoRuntime) error {
	c.mu.Lock()
	repo := rs.repo
	c.mu.Unlock()
	name := repo.Metadata.Name
	gen := repo.Metadata.Generation

	if repo.Spec.Suspend {
		c.mu.Lock()
		rs.desired = 0
		ev := c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
			setCondition(&st.Conditions, cond(v1alpha1.CondRunnerRegistered, v1alpha1.ConditionFalse,
				"Suspended", "listener stopped because spec.suspend is set"), c.clk.Now())
			st.ObservedGeneration = gen
			st.PendingJobs = 0
		})
		c.mu.Unlock()
		c.emit(ev)
		<-ctx.Done()
		return nil
	}

	cred, err := c.deps.Creds.Get(repo.Spec.CredentialRef)
	if err != nil {
		c.recordCredentialMissing(ctx, name, repo.Spec.CredentialRef, gen, err)
		return errBlocked{reason: fmt.Sprintf("credential %q: %v", repo.Spec.CredentialRef, err)}
	}

	if blocked, _ := c.runPreflight(ctx, repo, cred); blocked {
		return errBlocked{reason: "preflight found a blocking condition"}
	}
	if ctx.Err() != nil {
		return nil
	}

	profile, err := c.profileFor(repo)
	if err != nil {
		c.setRegistered(name, v1alpha1.ConditionFalse, "ProfileMissing", err.Error()+"; fix spec.profile or the daemon config")
		return errBlocked{reason: err.Error()}
	}

	c.applyCacheLimits(repo)

	api, err := c.deps.ScaleSetFactory(repo, cred)
	if err != nil {
		c.setRegistered(name, v1alpha1.ConditionFalse, "ClientError", err.Error())
		return fmt.Errorf("creating scale set client: %w", err)
	}
	ssID, err := c.ensureScaleSet(ctx, rs, repo, api)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		c.setRegistered(name, v1alpha1.ConditionFalse, "ScaleSetError", err.Error())
		return err
	}

	cap := c.repoCap(repo)
	warmMin, warmTTL := c.warmPoolFor(repo, cap)

	c.mu.Lock()
	rs.api = api
	// The new session reports the current assignment immediately (the
	// listener calls HandleDesiredRunnerCount with its initial statistics
	// as soon as the session opens), which also applies warmMin.
	rs.assigned, rs.desired = 0, 0
	rs.warmMin, rs.warmTTL = warmMin, warmTTL
	c.mu.Unlock()

	c.goTracked(func() { c.cleanupStaleRunners(ctx, repo, cred) })

	pumpCtx, stopPump := context.WithCancel(ctx)
	pumpDone := make(chan struct{})
	pc := pumpConfig{
		repo: repo, api: api, scaleSetID: ssID, profile: profile, cap: cap,
		image: repo.Spec.Image, env: mergeEnv(c.set.ExtraEnv, repo.Spec.Env), cache: c.cacheEnabled(repo),
		warmTTL: warmTTL,
	}
	if pc.image == "" {
		pc.image = c.set.DefaultImage
	}
	go func() {
		defer close(pumpDone)
		c.pump(pumpCtx, rs, pc)
	}()
	defer func() {
		stopPump()
		<-pumpDone
	}()

	return c.runListener(ctx, rs, repo, cred, api, ssID)
}

func mergeEnv(layers ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, l := range layers {
		for k, v := range l {
			out[k] = v
		}
	}
	return out
}

// runListener keeps a message session open. Session creation failures are
// retried with backoff; after maxSessionFailures consecutive failures the
// error bubbles up so the outer loop re-validates credentials and the scale
// set (it may have been deleted on GitHub).
func (c *Controller) runListener(ctx context.Context, rs *repoRuntime, repo v1alpha1.Repository, cred core.Credential, api ScaleSetAPI, ssID int) error {
	name := repo.Metadata.Name
	log := c.log.With(slog.String("repo", name), slog.Int("scaleSetID", ssID))
	bo := backoff{min: time.Second, max: 2 * time.Minute}
	failures := 0
	for {
		sess, err := api.MessageSessionClient(ctx, ssID, c.owner)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			d := bo.next()
			if isSessionConflict(err) {
				// The previous owner's session lingers until it expires
				// server-side; retrying quickly only produces more conflicts.
				d = max(d, sessionConflictWait)
				c.setRegistered(name, v1alpha1.ConditionFalse, "SessionConflict",
					"another listener still holds the scale set session; retrying until it expires")
				log.Warn("message session conflict", slog.Duration("retryIn", d))
			} else {
				failures++
				c.setRegistered(name, v1alpha1.ConditionFalse, "SessionError", err.Error())
				if failures >= maxSessionFailures {
					return fmt.Errorf("creating message session: %w", err)
				}
				log.Warn("creating message session failed", slog.Any("err", err), slog.Duration("retryIn", d))
			}
			if !sleep(ctx, c.clk, d) {
				return nil
			}
			continue
		}

		c.setRegistered(name, v1alpha1.ConditionTrue, "SessionActive",
			fmt.Sprintf("scale set %d (%q) registered; listener session active", ssID, scaleSetName(repo.Spec.Labels)))
		c.startCanary(ctx, rs, repo, cred)

		started := c.clk.Now()
		err = c.listen(ctx, rs, sess, ssID, c.repoCap(repo), log)
		c.closeSession(sess, log)
		if ctx.Err() != nil {
			return nil
		}
		if c.clk.Now().Sub(started) >= stableRun {
			bo.reset()
			failures = 0
		}
		failures++
		c.setRegistered(name, v1alpha1.ConditionFalse, "ListenerError", err.Error())
		c.event(name, core.EventWarning, "ListenerError", "listener stopped: %v", err)
		if failures >= maxSessionFailures {
			return fmt.Errorf("listener: %w", err)
		}
		d := bo.next()
		log.Warn("listener stopped; recreating session", slog.Any("err", err), slog.Duration("retryIn", d))
		if !sleep(ctx, c.clk, d) {
			return nil
		}
	}
}

func (c *Controller) listen(ctx context.Context, rs *repoRuntime, sess SessionClient, ssID, maxRunners int, log *slog.Logger) error {
	l, err := listener.New(c.filterJobs(rs, sess, log), listener.Config{ScaleSetID: ssID, MaxRunners: maxRunners, Logger: log.WithGroup("listener")})
	if err != nil {
		return fmt.Errorf("creating listener: %w", err)
	}
	if err := l.Run(ctx, &scaler{c: c, rs: rs, cap: maxRunners}); err != nil {
		return err
	}
	return errors.New("listener returned without error")
}

// closeSession deletes the session on the service so the next listener (or
// the next daemon start) does not hit a conflict.
func (c *Controller) closeSession(sess SessionClient, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionCloseTimeout)
	defer cancel()
	if err := sess.Close(ctx); err != nil {
		log.Debug("closing message session", slog.Any("err", err))
	}
}

func (c *Controller) setRegistered(name string, st v1alpha1.ConditionStatus, reason, msg string) {
	c.mu.Lock()
	rs := c.repos[name]
	if rs == nil {
		c.mu.Unlock()
		return
	}
	ev := c.updateStatusLocked(rs, func(s *v1alpha1.RepositoryStatus) {
		setCondition(&s.Conditions, cond(v1alpha1.CondRunnerRegistered, st, reason, msg), c.clk.Now())
		s.ObservedGeneration = rs.repo.Metadata.Generation
		if condStatus(s.Conditions, v1alpha1.CondHealthy) == v1alpha1.ConditionUnknown {
			setCondition(&s.Conditions, cond(v1alpha1.CondHealthy, v1alpha1.ConditionTrue, "BreakerClosed", "no recent infrastructure failures"), c.clk.Now())
		}
	})
	c.mu.Unlock()
	c.emit(ev)
}

// ensureScaleSet finds or creates the repository's scale set and corrects
// label drift. A scale set left behind by a rename (first label or runner
// group changed) is deleted, otherwise GitHub could keep assigning jobs to a
// scale set nobody listens on.
func (c *Controller) ensureScaleSet(ctx context.Context, rs *repoRuntime, repo v1alpha1.Repository, api ScaleSetAPI) (int, error) {
	name := repo.Metadata.Name
	ssName := scaleSetName(repo.Spec.Labels)
	groupID := 1 // the "default" group always has id 1 (as in ARC)
	if !strings.EqualFold(repo.Spec.RunnerGroup, defaultRunnerGroup) && repo.Spec.RunnerGroup != "" {
		g, err := api.GetRunnerGroupByName(ctx, repo.Spec.RunnerGroup)
		if err != nil {
			return 0, fmt.Errorf("resolving runner group %q: %w", repo.Spec.RunnerGroup, err)
		}
		groupID = g.ID
	}
	want := make([]scaleset.Label, 0, len(repo.Spec.Labels))
	for _, l := range repo.Spec.Labels {
		want = append(want, scaleset.Label{Name: l, Type: "System"})
	}
	desired := &scaleset.RunnerScaleSet{
		Name:          ssName,
		RunnerGroupID: groupID,
		Labels:        want,
		// Images pin the runner version; self-update would fight that.
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}

	ss, err := api.GetRunnerScaleSet(ctx, groupID, ssName)
	if err != nil {
		return 0, fmt.Errorf("looking up scale set %q: %w", ssName, err)
	}
	switch {
	case ss == nil:
		ss, err = api.CreateRunnerScaleSet(ctx, desired)
		if err != nil {
			return 0, fmt.Errorf("creating scale set %q: %w", ssName, err)
		}
		c.event(name, core.EventNormal, "ScaleSetCreated", "created scale set %q (id %d) with labels %v", ssName, ss.ID, repo.Spec.Labels)
	case !sameLabels(ss.Labels, repo.Spec.Labels):
		id := ss.ID
		ss, err = api.UpdateRunnerScaleSet(ctx, id, desired)
		if err != nil {
			return 0, fmt.Errorf("updating labels of scale set %q: %w", ssName, err)
		}
		if ss == nil || ss.ID == 0 {
			ss = &scaleset.RunnerScaleSet{ID: id}
		}
		c.event(name, core.EventNormal, "ScaleSetUpdated", "scale set %q labels set to %v", ssName, repo.Spec.Labels)
	}

	c.mu.Lock()
	old := rs.status.ScaleSetID
	ev := c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) { st.ScaleSetID = ss.ID })
	c.mu.Unlock()
	c.emit(ev)
	if old != 0 && old != ss.ID {
		if err := api.DeleteRunnerScaleSet(ctx, old); err != nil {
			c.event(name, core.EventWarning, "ScaleSetCleanupFailed", "could not delete previous scale set %d: %v", old, err)
		} else {
			c.event(name, core.EventNormal, "ScaleSetDeleted", "deleted previous scale set %d", old)
		}
	}
	return ss.ID, nil
}

func sameLabels(have []scaleset.Label, want []string) bool {
	h := map[string]bool{}
	for _, l := range have {
		h[strings.ToLower(l.Name)] = true
	}
	w := map[string]bool{}
	for _, l := range want {
		w[strings.ToLower(l)] = true
	}
	if len(h) != len(w) {
		return false
	}
	for k := range w {
		if !h[k] {
			return false
		}
	}
	return true
}

func (c *Controller) recordCredentialMissing(ctx context.Context, name, ref string, gen int64, err error) {
	msg := fmt.Sprintf("credential %q is not available (%v). Store it with `lanternctl creds set %s`.", ref, err, ref)
	_ = c.mutateStatus(ctx, name, func(st *v1alpha1.RepositoryStatus) {
		setCondition(&st.Conditions, cond(v1alpha1.CondCredentialValid, v1alpha1.ConditionFalse, "CredentialNotFound", msg), c.clk.Now())
		st.ObservedGeneration = gen
	})
}

// runPreflight evaluates the repository and stores conditions and findings.
// It reports whether the repository is blocked and whether that changed.
func (c *Controller) runPreflight(ctx context.Context, repo v1alpha1.Repository, cred core.Credential) (blocked, changed bool) {
	name := repo.Metadata.Name
	res := c.deps.Preflight.Run(ctx, repo, cred)
	if ctx.Err() != nil {
		return false, false
	}
	now := c.clk.Now()
	gen := repo.Metadata.Generation
	err := c.mutateStatus(ctx, name, func(st *v1alpha1.RepositoryStatus) {
		wasBlocked := blockingCondition(*st) != nil
		for _, cd := range res.Conditions {
			if contains(controllerOwned, cd.Type) {
				continue
			}
			cd.ObservedGeneration = gen
			setCondition(&st.Conditions, cd, now)
		}
		st.Findings = res.Findings
		// nil means the workflows could not be read; the job filter keeps
		// resolving jobs against the last known list.
		if res.Jobs != nil {
			st.Jobs = toStatusJobs(res.Jobs)
		}
		st.LastPreflight = &now
		// Token facts come from a successful GitHub response; when preflight
		// could not get one (outage, 401, 404) keep the last known expiry.
		if res.Token.Kind != "" {
			st.TokenExpiresAt = res.Token.ExpiresAt
		}
		st.ObservedGeneration = gen
		blocked = blockingCondition(*st) != nil
		changed = blocked != wasBlocked
	})
	if err != nil {
		c.log.Warn("storing preflight result", slog.String("repo", name), slog.Any("err", err))
	}
	c.mu.Lock()
	if rs := c.repos[name]; rs != nil && res.Repo.DefaultBranch != "" {
		rs.defaultBranch = res.Repo.DefaultBranch
	}
	c.mu.Unlock()

	if exp := res.Token.ExpiresAt; exp != nil && exp.Sub(now) < tokenExpiryWarning {
		sev, verb := "warning", "expires"
		if !exp.After(now) {
			sev, verb = "critical", "expired"
		}
		text := fmt.Sprintf("The token in credential %q (used by %s) %s %s. Rotate it and run `lanternctl creds set %s`.",
			cred.Ref, repo.Spec.GitHub, verb, exp.Format("2006-01-02"), cred.Ref)
		c.alert(core.Alert{Key: "token-expiry/" + cred.Ref, Severity: sev, RepoName: name, Title: "Lantern: GitHub token " + verb + " soon", Text: text})
	}
	return blocked, changed
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// startCanary initialises CanaryPassed once the listener is live and, in
// dispatch mode, triggers the configured workflow once per generation.
func (c *Controller) startCanary(ctx context.Context, rs *repoRuntime, repo v1alpha1.Repository, cred core.Credential) {
	now := c.clk.Now()
	gen := repo.Metadata.Generation
	c.mu.Lock()
	if condStatus(rs.status.Conditions, v1alpha1.CondCanaryPassed) == v1alpha1.ConditionTrue {
		c.mu.Unlock()
		return
	}
	var ev *core.Event
	dispatch := false
	switch repo.Spec.Canary.Mode {
	case v1alpha1.CanaryOff:
		ev = c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
			setCondition(&st.Conditions, cond(v1alpha1.CondCanaryPassed, v1alpha1.ConditionTrue, "Disabled", "canary disabled by spec.canary.mode=off"), now)
		})
	case v1alpha1.CanaryDispatch:
		if rs.canaryGen != gen {
			rs.canaryGen = gen
			rs.canarySince = now
			dispatch = true
		}
	default:
		if rs.canarySince.IsZero() {
			rs.canarySince = now
		}
		ev = c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
			if condStatus(st.Conditions, v1alpha1.CondCanaryPassed) != v1alpha1.ConditionFalse {
				setCondition(&st.Conditions, cond(v1alpha1.CondCanaryPassed, v1alpha1.ConditionUnknown, "WaitingForJob",
					fmt.Sprintf("waiting for the first job to complete on Lantern (timeout %s)", repo.Spec.Canary.Timeout)), now)
			}
		})
	}
	ref := repo.Spec.Canary.Ref
	if ref == "" {
		ref = rs.defaultBranch
	}
	c.mu.Unlock()
	c.emit(ev)
	if !dispatch {
		return
	}

	status, reason, msg := v1alpha1.ConditionUnknown, "Dispatched", ""
	gh, err := c.deps.GitHubFactory(repo, cred)
	var runID int64
	if err == nil {
		runID, err = gh.DispatchWorkflow(ctx, repo.Spec.Canary.Workflow, ref)
	}
	if err != nil {
		status, reason = v1alpha1.ConditionFalse, "DispatchFailed"
		msg = fmt.Sprintf("dispatching %s@%s failed: %v; check Actions: write permission and that the workflow has a workflow_dispatch trigger", repo.Spec.Canary.Workflow, ref, err)
	} else {
		msg = fmt.Sprintf("dispatched %s@%s (run %d); waiting for it to complete", repo.Spec.Canary.Workflow, ref, runID)
	}
	c.mu.Lock()
	ev = c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
		setCondition(&st.Conditions, cond(v1alpha1.CondCanaryPassed, status, reason, msg), c.clk.Now())
	})
	c.mu.Unlock()
	c.emit(ev)
	c.event(repo.Metadata.Name, core.EventNormal, "CanaryDispatched", "%s", msg)
}

// cleanupStaleRunners deletes offline lnt-* registrations we do not track,
// e.g. from a crash between JIT generation and container start.
func (c *Controller) cleanupStaleRunners(ctx context.Context, repo v1alpha1.Repository, cred core.Credential) {
	name := repo.Metadata.Name
	gh, err := c.deps.GitHubFactory(repo, cred)
	if err != nil {
		c.log.Warn("stale runner cleanup: creating GitHub client", slog.String("repo", name), slog.Any("err", err))
		return
	}
	list, err := gh.ListRunners(ctx)
	if err != nil {
		c.log.Warn("stale runner cleanup: listing runners", slog.String("repo", name), slog.Any("err", err))
		return
	}
	removed := 0
	for _, r := range list {
		if !strings.HasPrefix(r.Name, runnerPrefix) || r.Busy || !strings.EqualFold(r.Status, "offline") {
			continue
		}
		c.mu.Lock()
		_, live := c.runners[r.Name]
		c.mu.Unlock()
		if live {
			continue
		}
		if err := gh.DeleteRunner(ctx, r.ID); err != nil {
			c.log.Warn("deleting stale runner", slog.String("repo", name), slog.String("runner", r.Name), slog.Any("err", err))
			continue
		}
		removed++
	}
	if removed > 0 {
		c.event(name, core.EventNormal, "StaleRunnersRemoved", "removed %d offline runner registrations left by earlier runs", removed)
	}
}
