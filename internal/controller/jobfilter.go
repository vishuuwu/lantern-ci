package controller

import (
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// maxOfferedJobs bounds the remembered JobAvailable messages. The listener
// acquires right after each message, so the map stays tiny; the bound only
// guards against a service that offers jobs without us ever acquiring.
const maxOfferedJobs = 4096

// jobFilter wraps a message session and applies spec.jobs: it remembers the
// JobAvailable messages GetMessage returns and drops the jobs the selection
// rejects from AcquireJobs, so GitHub leaves them for other runners.
type jobFilter struct {
	SessionClient
	c   *Controller
	rs  *repoRuntime
	log *slog.Logger

	mu      sync.Mutex
	offered map[int64]*scaleset.JobAvailable
}

func (c *Controller) filterJobs(rs *repoRuntime, sess SessionClient, log *slog.Logger) *jobFilter {
	return &jobFilter{SessionClient: sess, c: c, rs: rs, log: log, offered: map[int64]*scaleset.JobAvailable{}}
}

func (f *jobFilter) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	msg, err := f.SessionClient.GetMessage(ctx, lastMessageID, maxCapacity)
	if msg != nil && len(msg.JobAvailableMessages) > 0 {
		f.mu.Lock()
		if len(f.offered)+len(msg.JobAvailableMessages) > maxOfferedJobs {
			clear(f.offered)
		}
		for _, j := range msg.JobAvailableMessages {
			if j != nil {
				f.offered[j.RunnerRequestID] = j
			}
		}
		f.mu.Unlock()
	}
	return msg, err
}

// AcquireJobs acquires only the accepted jobs. When none remains it skips
// the API call: acquiring nothing is a no-op on the service anyway.
func (f *jobFilter) AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error) {
	keep := make([]int64, 0, len(requestIDs))
	for _, id := range requestIDs {
		f.mu.Lock()
		j := f.offered[id]
		delete(f.offered, id)
		f.mu.Unlock()
		if f.c.acceptJob(f.rs, id, j, f.log) {
			keep = append(keep, id)
		}
	}
	if len(keep) == 0 {
		return []int64{}, nil
	}
	return f.SessionClient.AcquireJobs(ctx, keep)
}

// acceptJob applies spec.jobs to one offered job, resolving its key against
// the latest preflight job list.
func (c *Controller) acceptJob(rs *repoRuntime, requestID int64, j *scaleset.JobAvailable, log *slog.Logger) bool {
	c.mu.Lock()
	sel := rs.repo.Spec.Jobs
	jobs := rs.status.Jobs
	c.mu.Unlock()

	name, key := "request "+strconv.FormatInt(requestID, 10), ""
	ref := ""
	if j != nil {
		name, ref = j.JobDisplayName, j.JobWorkflowRef
		key = resolveJobKey(jobs, ref, j.JobDisplayName)
	}
	ok, reason := sel.Accepts(key)
	if ok {
		log.Debug("accepting job", slog.String("job", name), slog.String("key", key), slog.String("reason", reason))
		return true
	}
	log.Debug("rejecting job; leaving it for other runners", slog.String("job", name), slog.String("key", key),
		slog.String("workflowRef", ref), slog.String("reason", reason))

	throttle := key
	if throttle == "" {
		throttle = "?" + name
	}
	now := c.clk.Now()
	c.mu.Lock()
	if rs.skipEventAt == nil {
		rs.skipEventAt = map[string]time.Time{}
	}
	last, seen := rs.skipEventAt[throttle]
	emit := !seen || now.Sub(last) >= skippedEventInterval
	if emit {
		if len(rs.skipEventAt) >= maxOfferedJobs {
			clear(rs.skipEventAt)
		}
		rs.skipEventAt[throttle] = now
	}
	c.mu.Unlock()
	if emit {
		display := name
		if key != "" && key != name {
			display = name + " (" + key + ")"
		}
		c.event(rs.name, core.EventNormal, "JobSkipped", "Skipped job %s: %s", display, reason)
	}
	return false
}

// resolveJobKey maps a JobAvailable's workflow ref
// ("owner/repo/.github/workflows/ci.yml@refs/heads/main") and display name
// to a "ci.yml:job-id" key from jobs, or "" when it cannot. A job matches on
// its name: if set (expressions in it match anything), otherwise its id; a
// matrix leg is displayed as "<name> (<values>)" and a job of a called
// reusable workflow as "<caller> / <name>". Ambiguous matches resolve to "".
func resolveJobKey(jobs []v1alpha1.JobInfo, workflowRef, displayName string) string {
	file := workflowFile(workflowRef)
	if file == "" || displayName == "" {
		return ""
	}
	names := []string{displayName}
	if i := strings.LastIndex(displayName, " / "); i >= 0 {
		names = append(names, displayName[i+len(" / "):])
	}
	for _, dn := range names {
		var exact, prefix []string
		for _, j := range jobs {
			if !strings.EqualFold(j.Workflow, file) {
				continue
			}
			pattern := j.Name
			if pattern == "" {
				pattern = j.JobID
			}
			switch matchDisplayName(pattern, dn) {
			case matchExact:
				exact = appendUnique(exact, j.Key)
			case matchPrefix:
				prefix = appendUnique(prefix, j.Key)
			}
		}
		switch {
		case len(exact) == 1:
			return exact[0]
		case len(exact) > 1:
			return ""
		case len(prefix) == 1:
			return prefix[0]
		case len(prefix) > 1:
			return ""
		}
	}
	return ""
}

// workflowFile extracts "ci.yml" from a job workflow ref, or "".
func workflowFile(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	const dir = ".github/workflows/"
	i := strings.Index(ref, dir)
	if i < 0 || (i > 0 && ref[i-1] != '/') {
		return ""
	}
	file := ref[i+len(dir):]
	if file == "" || strings.Contains(file, "/") {
		return ""
	}
	return file
}

type displayMatch int

const (
	matchNone displayMatch = iota
	matchExact
	matchPrefix // matrix leg: "<name> (<values>)"
)

var exprRe = regexp.MustCompile(`\$\{\{.*?\}\}`)

func matchDisplayName(pattern, dn string) displayMatch {
	if !strings.Contains(pattern, "${{") {
		if strings.EqualFold(pattern, dn) {
			return matchExact
		}
		if len(dn) > len(pattern)+3 && strings.EqualFold(dn[:len(pattern)], pattern) &&
			strings.HasPrefix(dn[len(pattern):], " (") && strings.HasSuffix(dn, ")") {
			return matchPrefix
		}
		return matchNone
	}
	// A name with expressions (e.g. "Build ${{ matrix.os }}"): each
	// expression matches any text. Matrix values are part of the name
	// then, so GitHub adds no " (...)" suffix, but allow one anyway.
	var sb strings.Builder
	sb.WriteString("(?is)^")
	last := 0
	for _, loc := range exprRe.FindAllStringIndex(pattern, -1) {
		sb.WriteString(regexp.QuoteMeta(pattern[last:loc[0]]))
		sb.WriteString(".*?")
		last = loc[1]
	}
	sb.WriteString(regexp.QuoteMeta(pattern[last:]))
	re, err := regexp.Compile(sb.String() + `( \(.*\))?$`)
	if err != nil || !re.MatchString(dn) {
		return matchNone
	}
	// Wildcards make this weaker than a literal match.
	return matchPrefix
}

func appendUnique(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

// toStatusJobs copies preflight's job list into the API type.
func toStatusJobs(in []core.JobInfo) []v1alpha1.JobInfo {
	out := make([]v1alpha1.JobInfo, len(in))
	for i, j := range in {
		out[i] = v1alpha1.JobInfo(j)
	}
	return out
}
