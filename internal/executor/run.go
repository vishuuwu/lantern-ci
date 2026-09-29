package executor

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"

	"github.com/fastcode/lantern/internal/core"
)

// Run watches docker for runner exits and enforces timeouts until ctx is
// done, then closes Exits. If the event stream breaks (e.g. dockerd
// restarts) it reconnects with backoff and reconciles against the container
// list so exits during the gap are not lost.
func (e *Executor) Run(ctx context.Context) error {
	if !e.running.CompareAndSwap(false, true) {
		return errors.New("executor: Run called more than once")
	}
	defer close(e.exits)

	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		e.watchdog(ctx)
	}()

	backoff := minReconnectBackoff
	for {
		err := e.watch(ctx, func() { backoff = minReconnectBackoff })
		if ctx.Err() != nil {
			return nil
		}
		e.logger.Warn("docker event stream lost; reconnecting", "err", err, "retryIn", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-e.clock.After(backoff):
		}
		backoff = min(backoff*2, maxReconnectBackoff)
	}
}

// watch subscribes to events, reconciles, then processes events until the
// stream fails. connected is called once the subscription and reconcile
// succeeded, which resets the reconnect backoff.
func (e *Executor) watch(ctx context.Context, connected func()) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Subscribe before listing: an exit between the two then shows up in
	// both, and emitExit deduplicates.
	msgs, errs := e.docker.Events(sctx, events.ListOptions{Filters: filters.NewArgs(
		filters.Arg("type", string(events.ContainerEventType)),
		filters.Arg("label", LabelManaged+"=true"),
		filters.Arg("event", string(events.ActionDie)),
		filters.Arg("event", string(events.ActionOOM)),
	)})
	if err := e.reconcile(ctx); err != nil {
		return err
	}
	connected()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errs:
			if err == nil {
				err = io.EOF
			}
			return err
		case m := <-msgs:
			if !e.owns(m.Actor.Attributes) {
				continue
			}
			switch m.Action {
			case events.ActionDie:
				e.emitExit(ctx, m.Actor.ID, m.Actor.Attributes)
			case events.ActionOOM:
				s := e.sampleMemory(m.Actor.ID)
				e.logger.Warn("runner hit its memory limit", "runner", m.Actor.Attributes[LabelRunner], "container", shortID(m.Actor.ID),
					"memoryPeak", s.peak, "memoryPeakResident", s.resident)
			}
		}
	}
}

// reconcile emits exits for stopped runners not yet reported, and forgets
// reported containers that no longer exist.
func (e *Executor) reconcile(ctx context.Context) error {
	cs, err := e.listManaged(ctx, true)
	if err != nil {
		return err
	}
	present := make(map[string]struct{}, len(cs))
	for _, c := range cs {
		present[c.ID] = struct{}{}
	}
	e.mu.Lock()
	for id := range e.reported {
		if _, ok := present[id]; !ok {
			delete(e.reported, id)
		}
	}
	for id := range e.peaks {
		if _, ok := present[id]; !ok {
			delete(e.peaks, id)
		}
	}
	e.mu.Unlock()

	now := e.clock.Now()
	for _, c := range cs {
		switch {
		case c.State == container.StateExited || c.State == container.StateDead:
			e.emitExit(ctx, c.ID, c.Labels)
		case c.State == container.StateCreated && now.Sub(time.Unix(c.Created, 0)) > neverStartedGrace:
			// Created but never started: Start was interrupted between create
			// and start. Report it so its reservation is released and it is
			// removed; it never reached job-start, so it counts as infra.
			e.emitExit(ctx, c.ID, c.Labels)
		}
	}
	return nil
}

// neverStartedGrace keeps reconcile away from a container that a concurrent
// Start has created but not yet started.
const neverStartedGrace = 2 * time.Minute

// emitExit inspects a dead container, classifies the exit and sends it on
// Exits exactly once. It blocks until the consumer takes it or ctx ends.
// attrs are the event attributes (or list labels), used when the container
// is already gone.
func (e *Executor) emitExit(ctx context.Context, containerID string, attrs map[string]string) {
	e.mu.Lock()
	_, done := e.reported[containerID]
	e.mu.Unlock()
	if done {
		return
	}

	info, ok := e.exitInfo(ctx, containerID, attrs)
	if !ok {
		return
	}
	e.mu.Lock()
	e.reported[containerID] = struct{}{}
	delete(e.peaks, containerID)
	e.mu.Unlock()

	e.logger.Info("runner exited", "runner", info.ID, "repo", info.RepoName, "exitCode", info.ExitCode,
		"oomKilled", info.OOMKilled, "reason", info.Reason, "infra", info.Infra, "memoryPeak", info.MemoryPeak, "memoryPeakResident", info.MemoryPeakResident, "lastPhase", info.LastPhase)
	select {
	case e.exits <- info:
	case <-ctx.Done():
	}
}

func (e *Executor) exitInfo(ctx context.Context, containerID string, attrs map[string]string) (core.ExitInfo, bool) {
	labels := attrs
	info := core.ExitInfo{ContainerID: containerID, FinishedAt: e.clock.Now()}
	neverStarted := false

	c, err := e.docker.ContainerInspect(ctx, containerID)
	switch {
	case err == nil && c.ContainerJSONBase != nil && c.State != nil:
		if c.State.Running || c.State.Restarting {
			return core.ExitInfo{}, false // stale event
		}
		if c.Config != nil {
			labels = c.Config.Labels
		}
		info.ExitCode = c.State.ExitCode
		info.OOMKilled = c.State.OOMKilled
		neverStarted = c.State.Status == container.StateCreated
		if t, err := time.Parse(time.RFC3339Nano, c.State.FinishedAt); err == nil && !t.IsZero() {
			info.FinishedAt = t
		}
	case cerrdefs.IsNotFound(err) || err == nil:
		// Removed before we looked; the die event still has the exit code.
		info.ExitCode, _ = strconv.Atoi(attrs["exitCode"])
	default:
		e.logger.Warn("inspect exited runner; classifying from event only", "container", shortID(containerID), "err", err)
		info.ExitCode, _ = strconv.Atoi(attrs["exitCode"])
	}

	if !e.owns(labels) {
		return core.ExitInfo{}, false
	}
	info.ID = labels[LabelRunner]
	info.RepoName = labels[LabelRepo]
	if validateRunnerID(info.ID) != nil {
		e.logger.Warn("managed container without a valid runner label", "container", shortID(containerID))
		return core.ExitInfo{}, false
	}

	jobDir := e.jobDir(info.ID)
	ph, err := readPhases(filepath.Join(jobDir, metaDir, phaseFile))
	if err != nil {
		e.logger.Warn("read runner phase file", "runner", info.ID, "err", err)
		ph = phases{}
	}
	info.LastPhase = ph.last()
	// The cgroup is usually gone by now; earlier samples remain.
	s := e.sampleMemory(containerID)
	info.MemoryPeak, info.MemoryPeakResident = s.peak, s.resident
	info.Reason, info.Infra = classify(exitFacts{
		ExitCode:     info.ExitCode,
		OOMKilled:    info.OOMKilled,
		Phases:       ph,
		StopReason:   readStopReason(jobDir),
		NeverStarted: neverStarted,
	})
	return info, true
}

// watchdog periodically stops runners that exceeded their job timeout or
// never received a job within IdleTimeout, and reconciles so that exits the
// event stream missed and never-started containers are still reported.
func (e *Executor) watchdog(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.clock.After(e.watchdogInterval):
		}
		if err := e.sweep(ctx); err != nil && ctx.Err() == nil {
			e.logger.Warn("watchdog sweep", "err", err)
		}
		if err := e.reconcile(ctx); err != nil && ctx.Err() == nil {
			e.logger.Warn("watchdog reconcile", "err", err)
		}
	}
}

// sweep checks every running runner once and stops overdue ones
// concurrently, waiting for the stops so sweeps never overlap.
func (e *Executor) sweep(ctx context.Context) error {
	cs, err := e.listManaged(ctx, false)
	if err != nil {
		return err
	}
	now := e.clock.Now()
	var wg sync.WaitGroup
	for _, c := range cs {
		h, ok := handleFromLabels(c.ID, c.Labels, time.Unix(c.Created, 0))
		if !ok {
			continue
		}
		e.sampleMemory(c.ID)
		timeout, _ := strconv.ParseInt(c.Labels[LabelTimeout], 10, 64)
		idle := e.opts.IdleTimeout
		if secs, err := strconv.ParseInt(c.Labels[LabelIdleTimeout], 10, 64); err == nil && secs > 0 {
			idle = time.Duration(secs) * time.Second
		}
		ph, err := readPhases(filepath.Join(e.jobDir(h.ID), metaDir, phaseFile))
		if err != nil {
			e.logger.Warn("read runner phase file", "runner", h.ID, "err", err)
			continue
		}
		reason := overdue(now, h.StartedAt, time.Duration(timeout)*time.Second, idle, ph)
		if reason == "" || !e.markStopping(h.ID) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer e.unmarkStopping(h.ID)
			if err := e.stopWithReason(ctx, h.ID, reason, 0); err != nil {
				e.logger.Error("watchdog stop", "runner", h.ID, "reason", reason, "err", err)
			}
		}()
	}
	wg.Wait()
	return nil
}

type memSample struct{ peak, resident int64 }

// sampleMemory records containerID's memory.peak and resident memory and
// returns the highest of each seen.
func (e *Executor) sampleMemory(containerID string) memSample {
	var v memSample
	var err error
	switch {
	case e.opts.MemoryUsage != nil:
		v.peak, v.resident, err = e.opts.MemoryUsage(containerID)
	case e.opts.MemoryPeak != nil:
		v.peak, err = e.opts.MemoryPeak(containerID)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, done := e.reported[containerID]; done {
		return memSample{}
	}
	cur := e.peaks[containerID]
	if err == nil {
		cur.peak = max(cur.peak, v.peak)
		cur.resident = max(cur.resident, v.resident)
		e.peaks[containerID] = cur
	}
	return cur
}

// overdue returns the reason a runner should be stopped now, or "".
// The job timeout runs from job-start (queueing inside the runner does not
// count against the job); before that the idle timeout applies, and the job
// timeout still caps total lifetime so a runner can never live forever.
func overdue(now, created time.Time, timeout, idle time.Duration, ph phases) string {
	if start, ok := ph[PhaseJobStart]; ok {
		if timeout > 0 && now.Sub(start) > timeout {
			return ReasonTimeout
		}
		return ""
	}
	if idle > 0 && now.Sub(created) > idle {
		return ReasonIdleTimeout
	}
	if timeout > 0 && now.Sub(created) > timeout {
		return ReasonTimeout
	}
	return ""
}

func (e *Executor) markStopping(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, busy := e.stopping[id]; busy {
		return false
	}
	e.stopping[id] = struct{}{}
	return true
}

func (e *Executor) unmarkStopping(id string) {
	e.mu.Lock()
	delete(e.stopping, id)
	e.mu.Unlock()
}
