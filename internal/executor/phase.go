package executor

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Phases written by the runner entrypoint to /lantern/phase.
const (
	PhaseBoot         = "boot"
	PhaseDockerdReady = "dockerd-ready"
	PhaseRunnerStart  = "runner-start"
	PhaseJobStart     = "job-start"
	PhaseJobDone      = "job-done"
	PhaseExit         = "exit"
)

// Exit reasons reported in core.ExitInfo.Reason.
const (
	ReasonCompleted      = "completed"
	ReasonBadConfig      = "bad-config"
	ReasonDockerdFailed  = "dockerd-failed"
	ReasonRegisterFailed = "register-failed"
	ReasonOutOfDisk      = "out-of-disk"
	ReasonOOMKilled      = "oom-killed"
	ReasonTimeout        = "timeout"
	ReasonIdleTimeout    = "idle-timeout"
	ReasonStopped        = "stopped"
	ReasonNeverStarted   = "never-started"
	// Other non-zero exits are reported as "exit-<code>".
)

// Reserved exit codes from the runner container protocol.
var infraExitCodes = map[int]string{
	64: ReasonBadConfig,
	65: ReasonDockerdFailed,
	66: ReasonRegisterFailed,
	67: ReasonOutOfDisk,
}

const (
	phaseFile      = "phase"       // in meta/, written by the container
	stopReasonFile = "stop-reason" // in the job dir, written by us only
	metaDir        = "meta"
	// The phase file is container-writable; only its tail is read so a
	// hostile job cannot make the daemon read gigabytes.
	maxPhaseRead = 64 << 10
)

// phases records the first time each phase was reached.
type phases map[string]time.Time

func (p phases) reached(name string) bool { _, ok := p[name]; return ok }

var phaseOrder = []string{PhaseBoot, PhaseDockerdReady, PhaseRunnerStart, PhaseJobStart, PhaseJobDone}

func (p phases) last() string {
	for i := len(phaseOrder) - 1; i >= 0; i-- {
		if p.reached(phaseOrder[i]) {
			return phaseOrder[i]
		}
	}
	return ""
}

// readPhases parses a phase file. A missing file means no phase reached. The
// file lives in a directory the container controls, so it is opened without
// following symlinks and without blocking (a FIFO would otherwise hang us),
// and anything but a regular file is ignored.
func readPhases(path string) (phases, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return phases{}, nil
		}
		return nil, fmt.Errorf("open phase file: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat phase file: %w", err)
	}
	if !st.Mode().IsRegular() {
		return phases{}, nil
	}
	if st.Size() > maxPhaseRead {
		if _, err := f.Seek(-maxPhaseRead, io.SeekEnd); err != nil {
			return nil, fmt.Errorf("seek phase file: %w", err)
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPhaseRead))
	if err != nil {
		return nil, fmt.Errorf("read phase file: %w", err)
	}
	return parsePhases(data), nil
}

// parsePhases parses "<unix-ts> <phase> [detail]" lines, skipping junk.
func parsePhases(data []byte) phases {
	p := phases{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		ts, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		if _, seen := p[fields[1]]; !seen {
			p[fields[1]] = time.Unix(ts, 0)
		}
	}
	return p
}

// exitFacts is what classification needs to know about a stopped runner.
type exitFacts struct {
	ExitCode   int
	OOMKilled  bool
	Phases     phases
	StopReason string // set when Lantern stopped the runner deliberately
	// NeverStarted: the container was created but never started (Start was
	// interrupted), so no runner ever ran.
	NeverStarted bool
}

// classify decides the reason and whether the exit counts as an
// infrastructure failure (which feeds the repo's circuit breaker). Job step
// failures exit the runner with 0 and are never Infra.
func classify(f exitFacts) (reason string, infra bool) {
	if f.StopReason != "" {
		// We stopped it on purpose (timeout, idle, scale-down); whatever code
		// the runner died with is a consequence, not a fault.
		return f.StopReason, false
	}
	if f.NeverStarted {
		return ReasonNeverStarted, true
	}
	if f.ExitCode == 0 && !f.OOMKilled {
		return ReasonCompleted, false
	}
	if r, ok := infraExitCodes[f.ExitCode]; ok {
		return r, true
	}
	jobStarted := f.Phases.reached(PhaseJobStart)
	if f.OOMKilled {
		return ReasonOOMKilled, !jobStarted
	}
	return fmt.Sprintf("exit-%d", f.ExitCode), !jobStarted
}

// readStopReason returns the reason Lantern recorded when stopping id, if any.
func readStopReason(jobDir string) string {
	data, err := os.ReadFile(filepath.Join(jobDir, stopReasonFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// writeStopReason records why Lantern is stopping a runner, before the stop,
// so the exit is classified correctly even across a daemon restart. The first
// reason wins: a timeout followed by an operator stop is still a timeout.
func writeStopReason(jobDir, reason string) error {
	f, err := os.OpenFile(filepath.Join(jobDir, stopReasonFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record stop reason: %w", err)
	}
	if _, err := f.WriteString(reason + "\n"); err != nil {
		f.Close()
		return fmt.Errorf("record stop reason: %w", err)
	}
	return f.Close()
}
