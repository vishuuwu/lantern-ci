package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

const none = "<none>"

func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 8, 3, ' ', 0)
}

// row writes tab-separated cells; tabs and newlines inside a cell would
// break the alignment, so they are flattened.
func row(w io.Writer, cells ...string) {
	for i, c := range cells {
		cells[i] = strings.NewReplacer("\t", " ", "\n", " ", "\r", "").Replace(c)
	}
	fmt.Fprintln(w, strings.Join(cells, "\t"))
}

// humanDuration renders an age the way kubectl does: precise when short,
// coarse when long.
func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch s := int(d.Seconds()); {
	case s < 120:
		return fmt.Sprintf("%ds", s)
	case d < 10*time.Minute:
		return fmt.Sprintf("%dm%ds", s/60, s%60)
	case d < 3*time.Hour:
		return fmt.Sprintf("%dm", s/60)
	case d < 8*time.Hour:
		return fmt.Sprintf("%dh%dm", s/3600, (s%3600)/60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", s/3600)
	case d < 8*24*time.Hour:
		if h := (s % 86400) / 3600; h > 0 {
			return fmt.Sprintf("%dd%dh", s/86400, h)
		}
		return fmt.Sprintf("%dd", s/86400)
	case d < 2*365*24*time.Hour:
		return fmt.Sprintf("%dd", s/86400)
	default:
		return fmt.Sprintf("%dy", s/(365*86400))
	}
}

func age(now time.Time, t *time.Time) string {
	if t == nil || t.IsZero() {
		return "<unknown>"
	}
	return humanDuration(now.Sub(*t))
}

// timestamp renders an absolute time with a relative hint.
func timestamp(now time.Time, t *time.Time) string {
	if t == nil || t.IsZero() {
		return "<never>"
	}
	if t.After(now) {
		return fmt.Sprintf("%s (in %s)", t.UTC().Format(time.RFC3339), humanDuration(t.Sub(now)))
	}
	return fmt.Sprintf("%s (%s ago)", t.UTC().Format(time.RFC3339), humanDuration(now.Sub(*t)))
}

// formatBytes uses binary units, matching the quantities in lantern.yaml.
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi", "Ei"}
	v, i := float64(n)/unit, 0
	for v >= unit && i < len(units)-1 {
		v /= unit
		i++
	}
	return strconv.FormatFloat(v, 'f', 1, 64) + units[i]
}

// bar draws a fixed-width usage bar, e.g. [######..............].
func bar(ratio float64, width int) string {
	ratio = max(0, min(ratio, 1))
	filled := int(ratio*float64(width) + 0.5)
	return "[" + strings.Repeat("#", filled) + strings.Repeat(".", width-filled) + "]"
}

func orNone(s string) string {
	if s == "" {
		return none
	}
	return s
}

func joinOrNone(ss []string) string {
	if len(ss) == 0 {
		return none
	}
	return strings.Join(ss, ", ")
}

func mapOrNone(m map[string]string) string {
	if len(m) == 0 {
		return none
	}
	parts := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ", ")
}

func conditionStatus(conds []v1alpha1.Condition, t string) string {
	if c := v1alpha1.FindCondition(conds, t); c != nil {
		return string(c.Status)
	}
	return string(v1alpha1.ConditionUnknown)
}

func phase(r v1alpha1.Repository) string {
	if r.Status.Phase == "" {
		return string(v1alpha1.PhasePending)
	}
	return string(r.Status.Phase)
}

// ---------- get ----------

func renderRepoTable(w io.Writer, repos []v1alpha1.Repository, now time.Time, wide bool) {
	tw := newTabWriter(w)
	header := []string{"NAME", "GITHUB", "PHASE", "RUNNING", "PENDING", "READY", "AGE"}
	if wide {
		header = append(header, "PROFILE", "LABELS", "CUTOVER")
	}
	row(tw, header...)
	for _, r := range repos {
		cells := []string{
			r.Metadata.Name, r.Spec.GitHub, phase(r),
			strconv.Itoa(r.Status.RunningJobs), strconv.Itoa(r.Status.PendingJobs),
			conditionStatus(r.Status.Conditions, v1alpha1.CondReady),
			age(now, r.Metadata.CreationTimestamp),
		}
		if wide {
			cutover := "inactive"
			if r.Status.CutoverActive {
				cutover = "active"
			}
			cells = append(cells, orNone(r.Spec.Profile), joinOrNone(r.Spec.Labels), cutover)
		}
		row(tw, cells...)
	}
	tw.Flush()
}

// ---------- describe ----------

// conditionOrder is the order preflight evaluates conditions in.
var conditionOrder = []string{
	v1alpha1.CondCredentialValid, v1alpha1.CondRepoAccessible, v1alpha1.CondPermissionsSufficient,
	v1alpha1.CondActionsPolicyOK, v1alpha1.CondWorkflowsCompatible, v1alpha1.CondRunnerRegistered,
	v1alpha1.CondCanaryPassed, v1alpha1.CondHealthy, v1alpha1.CondReady,
}

func sortedConditions(conds []v1alpha1.Condition) []v1alpha1.Condition {
	out := slices.Clone(conds)
	rank := func(t string) int {
		if i := slices.Index(conditionOrder, t); i >= 0 {
			return i
		}
		return len(conditionOrder)
	}
	slices.SortStableFunc(out, func(a, b v1alpha1.Condition) int { return rank(a.Type) - rank(b.Type) })
	return out
}

func renderDescribe(w io.Writer, r v1alpha1.Repository, runners []core.RunnerRecord, events []core.Event, now time.Time) {
	tw := newTabWriter(w)
	s := r.Spec
	row(tw, "Name:", r.Metadata.Name)
	row(tw, "Labels:", mapOrNone(r.Metadata.Labels))
	row(tw, "Annotations:", mapOrNone(r.Metadata.Annotations))
	row(tw, "API Version:", r.APIVersion)
	row(tw, "Kind:", r.Kind)
	row(tw, "Generation:", strconv.FormatInt(r.Metadata.Generation, 10))
	row(tw, "Created:", timestamp(now, r.Metadata.CreationTimestamp))
	fmt.Fprintln(tw, "Spec:")
	row(tw, "  GitHub:", s.GitHub)
	if s.GitHubURL != "" && s.GitHubURL != v1alpha1.DefaultGitHubURL {
		row(tw, "  GitHub URL:", s.GitHubURL)
	}
	row(tw, "  Credential:", s.CredentialRef)
	row(tw, "  Runner Labels:", joinOrNone(s.Labels))
	row(tw, "  Runner Group:", orNone(s.RunnerGroup))
	row(tw, "  Profile:", orNone(s.Profile))
	row(tw, "  Max Concurrent Jobs:", orDaemonDefault(s.MaxConcurrentJobs))
	row(tw, "  Image:", orDefaultString(s.Image))
	row(tw, "  Fork Policy:", orNone(string(s.ForkPolicy)))
	row(tw, "  Cache:", describeCache(s.Cache))
	row(tw, "  Warm Pool:", describeWarmPool(s.WarmPool))
	row(tw, "  Canary:", describeCanary(s.Canary))
	row(tw, "  Cutover Variable:", orNone(s.Cutover.Variable))
	row(tw, "  Ignored Jobs:", joinOrNone(s.IgnoreJobs))
	row(tw, "  Env:", mapOrNone(s.Env))
	row(tw, "  Suspend:", strconv.FormatBool(s.Suspend))

	st := r.Status
	fmt.Fprintln(tw, "Status:")
	row(tw, "  Phase:", phase(r))
	row(tw, "  Observed Generation:", strconv.FormatInt(st.ObservedGeneration, 10))
	if st.ScaleSetID != 0 {
		row(tw, "  Scale Set ID:", strconv.Itoa(st.ScaleSetID))
	}
	row(tw, "  Running Jobs:", strconv.Itoa(st.RunningJobs))
	row(tw, "  Pending Jobs:", strconv.Itoa(st.PendingJobs))
	if s.WarmPool.Min > 0 {
		row(tw, "  Warm Pool Idle:", strconv.Itoa(st.WarmPoolSize))
		row(tw, "  Warm Pool Hits:", strconv.FormatInt(st.WarmPoolHits, 10))
	}
	row(tw, "  Cutover Active:", strconv.FormatBool(st.CutoverActive))
	row(tw, "  Last Job:", timestamp(now, st.LastJobAt))
	row(tw, "  Last Preflight:", timestamp(now, st.LastPreflight))
	if st.TokenExpiresAt != nil {
		row(tw, "  Token Expires:", timestamp(now, st.TokenExpiresAt))
	}

	renderConditions(tw, st.Conditions, now)
	renderFindings(tw, st.Findings)

	fmt.Fprintln(tw, "Runners:")
	if len(runners) == 0 {
		fmt.Fprintln(tw, "  "+none)
	} else {
		row(tw, "  ID", "STATE", "JOB", "RESULT", "AGE")
		for _, rn := range runners {
			row(tw, "  "+rn.ID, rn.State, orNone(rn.JobName), orNone(rn.JobResult), humanDuration(now.Sub(rn.CreatedAt)))
		}
	}

	fmt.Fprintln(tw, "Events:")
	if len(events) == 0 {
		fmt.Fprintln(tw, "  "+none)
	} else {
		row(tw, "  TYPE", "REASON", "AGE", "MESSAGE")
		for _, e := range events {
			row(tw, "  "+string(e.Type), e.Reason, humanDuration(now.Sub(e.Time)), e.Message)
		}
	}
	tw.Flush()
}

func renderConditions(tw io.Writer, conds []v1alpha1.Condition, now time.Time) {
	fmt.Fprintln(tw, "Conditions:")
	if len(conds) == 0 {
		fmt.Fprintln(tw, "  "+none)
		return
	}
	row(tw, "  TYPE", "STATUS", "REASON", "AGE", "MESSAGE")
	for _, c := range sortedConditions(conds) {
		row(tw, "  "+c.Type, string(c.Status), orNone(c.Reason), age(now, &c.LastTransitionTime), c.Message)
	}
}

var severityGroups = []struct {
	sev   v1alpha1.Severity
	title string
}{
	{v1alpha1.SeverityError, "Errors"},
	{v1alpha1.SeverityWarning, "Warnings"},
	{v1alpha1.SeverityInfo, "Info"},
}

// renderFindings groups findings by severity, most severe first, each with
// its location and fix on their own lines so long text stays readable.
func renderFindings(w io.Writer, findings []v1alpha1.Finding) {
	fmt.Fprintln(w, "Findings:")
	if len(findings) == 0 {
		fmt.Fprintln(w, "  "+none)
		return
	}
	flat := strings.NewReplacer("\t", " ", "\n", " ")
	for _, g := range severityGroups {
		var group []v1alpha1.Finding
		for _, f := range findings {
			if f.Severity == g.sev {
				group = append(group, f)
			}
		}
		if len(group) == 0 {
			continue
		}
		fmt.Fprintf(w, "  %s (%d):\n", g.title, len(group))
		for _, f := range group {
			head := fmt.Sprintf("    [%s/%s]", f.Check, f.Code)
			if f.Location != "" {
				head += " " + flat.Replace(f.Location)
			}
			fmt.Fprintln(w, head)
			fmt.Fprintln(w, "      "+flat.Replace(f.Message))
			if f.Fix != "" {
				fmt.Fprintln(w, "      Fix: "+flat.Replace(f.Fix))
			}
		}
	}
}

func orDaemonDefault(n int) string {
	if n == 0 {
		return "<daemon default>"
	}
	return strconv.Itoa(n)
}

func orDefaultString(s string) string {
	if s == "" {
		return "<daemon default>"
	}
	return s
}

func describeCache(c v1alpha1.CacheSpec) string {
	if c.Enabled != nil && !*c.Enabled {
		return "disabled"
	}
	parts := []string{"enabled"}
	parts = append(parts, "max leases "+orDaemonDefault(c.MaxLeases))
	parts = append(parts, "max size "+orDefaultString(c.MaxBytes))
	return strings.Join(parts, ", ")
}

func describeWarmPool(w v1alpha1.WarmPoolSpec) string {
	if w.Min <= 0 {
		return "disabled"
	}
	return fmt.Sprintf("min %d, ttl %s", w.Min, orDefaultString(w.TTL))
}

func describeCanary(c v1alpha1.CanarySpec) string {
	mode := string(c.Mode)
	if mode == "" {
		mode = string(v1alpha1.CanaryPassive)
	}
	if c.Mode == v1alpha1.CanaryDispatch {
		mode += " " + c.Workflow
		if c.Ref != "" {
			mode += "@" + c.Ref
		}
	}
	if c.Mode != v1alpha1.CanaryOff && c.Timeout != "" {
		mode += ", timeout " + c.Timeout
	}
	return mode
}

// hasBlockingErrors reports whether preflight left the repository unable
// to onboard: an error finding or the Blocked phase.
func hasBlockingErrors(r v1alpha1.Repository) (int, bool) {
	n := 0
	for _, f := range r.Status.Findings {
		if f.Severity == v1alpha1.SeverityError {
			n++
		}
	}
	return n, n > 0 || r.Status.Phase == v1alpha1.PhaseBlocked
}

// renderPreflight shows the outcome of a preflight run.
func renderPreflight(w io.Writer, r v1alpha1.Repository, now time.Time) {
	tw := newTabWriter(w)
	row(tw, "Name:", r.Metadata.Name)
	row(tw, "GitHub:", r.Spec.GitHub)
	row(tw, "Phase:", phase(r))
	renderConditions(tw, r.Status.Conditions, now)
	renderFindings(tw, r.Status.Findings)
	tw.Flush()
}

// ---------- runners / events ----------

func renderRunners(w io.Writer, runners []core.RunnerRecord, now time.Time, wide bool) {
	tw := newTabWriter(w)
	header := []string{"ID", "REPO", "STATE", "JOB", "RESULT", "AGE"}
	if wide {
		header = append(header, "WORKFLOW", "CONTAINER", "LEASE", "MEMORY", "EXIT", "REASON")
	}
	row(tw, header...)
	for _, r := range runners {
		cells := []string{r.ID, r.RepoName, r.State, orNone(r.JobName), orNone(r.JobResult), humanDuration(now.Sub(r.CreatedAt))}
		if wide {
			exit := "-"
			if r.ExitCode != nil {
				exit = strconv.Itoa(*r.ExitCode)
				if r.Infra {
					exit += " (infra)"
				}
			}
			container := r.ContainerID
			if len(container) > 12 {
				container = container[:12]
			}
			cells = append(cells, orNone(r.WorkflowRef), orNone(container), orNone(r.LeaseID),
				formatBytes(r.TicketMem), exit, orNone(r.Reason))
		}
		row(tw, cells...)
	}
	tw.Flush()
}

func renderEvents(w io.Writer, events []core.Event, now time.Time, withRepo bool) {
	tw := newTabWriter(w)
	if withRepo {
		row(tw, "AGE", "TYPE", "REPO", "REASON", "MESSAGE")
	} else {
		row(tw, "AGE", "TYPE", "REASON", "MESSAGE")
	}
	for _, e := range events {
		if withRepo {
			repo := e.RepoName
			if repo == "" {
				repo = "<system>"
			}
			row(tw, humanDuration(now.Sub(e.Time)), string(e.Type), repo, e.Reason, e.Message)
		} else {
			row(tw, humanDuration(now.Sub(e.Time)), string(e.Type), e.Reason, e.Message)
		}
	}
	tw.Flush()
}

// ---------- status ----------

func renderStatus(w io.Writer, st core.SystemStatus, now time.Time) {
	tw := newTabWriter(w)
	started := st.StartedAt
	row(tw, "Version:", orNone(st.Version))
	row(tw, "Started:", timestamp(now, &started))
	row(tw, "Runtime:", orNone(st.Runtime))

	h := st.Host
	fmt.Fprintln(tw, "Host:")
	row(tw, "  CPUs:", strconv.Itoa(h.NumCPU))
	row(tw, "  Memory:", fmt.Sprintf("%s total, %s reserved by other services", formatBytes(h.MemTotal), formatBytes(h.OtherMemoryMin)))
	row(tw, "  Kernel:", orNone(h.KernelVersion))
	row(tw, "  Cgroup v2:", fmt.Sprintf("%s (docker systemd driver: %s)", yesNo(h.CgroupV2), yesNo(h.SystemdCgroup)))
	row(tw, "  Docker Runtimes:", joinOrNone(h.DockerRuntimes))
	row(tw, "  Data Filesystem:", fmt.Sprintf("%s (project quota: %s)", orNone(h.DataDirFS), yesNo(h.XFSProjectQuota)))

	b := st.Budget
	fmt.Fprintln(tw, "Budget:")
	memRatio := 0.0
	if b.MemoryBudget > 0 {
		memRatio = float64(b.MemoryReserved) / float64(b.MemoryBudget)
	}
	row(tw, "  Memory:", fmt.Sprintf("%s %s / %s reserved (%.0f%%)", bar(memRatio, 20),
		formatBytes(b.MemoryReserved), formatBytes(b.MemoryBudget), memRatio*100))
	row(tw, "  Elastic Ceiling:", fmt.Sprintf("floor %s, now %s, max %s",
		formatBytes(b.MemoryFloor), formatBytes(b.MemoryCeiling), formatBytes(b.MemoryCeilingMax)))
	runRatio := 0.0
	if b.MaxRunners > 0 {
		runRatio = float64(b.Runners) / float64(b.MaxRunners)
	}
	row(tw, "  Runners:", fmt.Sprintf("%s %d / %d", bar(runRatio, 20), b.Runners, b.MaxRunners))
	row(tw, "  Disk:", fmt.Sprintf("%s %.0f%% used, %s free, %.0f%% inodes free", bar(b.DiskUsedPct/100, 20),
		b.DiskUsedPct, formatBytes(b.DiskFreeBytes), b.InodesFreePct))
	row(tw, "  Pressure (avg10):", fmt.Sprintf("cpu %.1f%%, memory %.1f%%, io %.1f%%", b.PSI.CPU, b.PSI.Memory, b.PSI.IO))
	if b.Device != "" {
		row(tw, "  Disk I/O:", fmt.Sprintf("device %s busy %.1f%% (host-wide io pressure %.1f%%)", b.Device, b.DeviceIOBusyPercent, b.PSI.IO))
	} else {
		row(tw, "  Disk I/O:", fmt.Sprintf("device unresolved; gating on host-wide io pressure %.1f%%", b.PSI.IO))
	}
	if b.LastDenial != "" {
		row(tw, "  Last Denial:", fmt.Sprintf("%s (%s ago)", b.LastDenial, humanDuration(now.Sub(b.LastDenialAt))))
	}
	perRepo := make([]string, 0, len(b.PerRepo))
	for _, k := range slices.Sorted(maps.Keys(b.PerRepo)) {
		perRepo = append(perRepo, fmt.Sprintf("%s=%d", k, b.PerRepo[k]))
	}
	row(tw, "  Runners Per Repo:", joinOrNone(perRepo))

	fmt.Fprintln(tw, "Breakers:")
	var tripped []string
	for _, k := range slices.Sorted(maps.Keys(st.Breakers)) {
		if bs := st.Breakers[k]; bs.Open || bs.Failures > 0 {
			tripped = append(tripped, k)
		}
	}
	if len(tripped) == 0 {
		fmt.Fprintln(tw, "  all closed")
	} else {
		row(tw, "  REPO", "STATE", "FAILURES", "OPENED", "RETRY", "LAST REASON")
		for _, k := range tripped {
			bs := st.Breakers[k]
			state, retry := "closed", "-"
			if bs.Open {
				state = "open"
				if !bs.RetryAt.IsZero() {
					retry = "in " + humanDuration(bs.RetryAt.Sub(now))
				}
			}
			row(tw, "  "+k, state, strconv.Itoa(bs.Failures), strconv.Itoa(bs.OpenedCount), retry, orNone(bs.LastReason))
		}
	}

	fmt.Fprintln(tw, "Cache:")
	if len(st.Cache) == 0 {
		fmt.Fprintln(tw, "  "+none)
	} else {
		for _, k := range slices.Sorted(maps.Keys(st.Cache)) {
			row(tw, "  "+k+":", formatBytes(st.Cache[k]))
		}
	}

	fmt.Fprintln(tw, "Warnings:")
	if len(st.Warnings) == 0 {
		fmt.Fprintln(tw, "  "+none)
	}
	for _, warn := range st.Warnings {
		fmt.Fprintln(tw, "  - "+warn)
	}
	tw.Flush()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
