package preflight

import (
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/rhysd/actionlint"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// JobClass says where a job's runs-on sends it.
type JobClass string

const (
	// JobLantern: every possible runs-on is served by Lantern's labels.
	JobLantern JobClass = "Lantern"
	// JobMixed: some evaluations land on Lantern, others elsewhere (a
	// cutover toggle or a fork/branch conditional).
	JobMixed JobClass = "Mixed"
	// JobGitHubHosted: stays on GitHub-hosted runners.
	JobGitHubHosted JobClass = "GitHubHosted"
	// JobOtherSelfHosted: needs self-hosted labels Lantern does not register.
	JobOtherSelfHosted JobClass = "OtherSelfHosted"
	// JobUnresolved: runs-on depends on something preflight cannot evaluate.
	JobUnresolved JobClass = "Unresolved"
	// JobIgnored: listed in spec.ignoreJobs.
	JobIgnored JobClass = "Ignored"
	// JobRemote: calls a reusable workflow in another repository.
	JobRemote JobClass = "RemoteReusable"
)

// JobReport is the classification of one job.
type JobReport struct {
	File string // workflow file name, e.g. "ci.yml"
	Job  string // job id
	Line int
	// Via is the calling job ("ci.yml job build") when the job was reached
	// through a local reusable workflow.
	Via     string
	Class   JobClass
	Targets []string // each possible runs-on, e.g. "[self-hosted, billy-ci]"
}

// WorkflowInput is what workflow analysis knows about the repository.
type WorkflowInput struct {
	// RepoName is the Repository's metadata.name, used in suggested commands.
	RepoName string
	// OurLabels are the labels Lantern registers for the repository.
	OurLabels []string
	// RunnerGroup is Lantern's runner group ("" = "default").
	RunnerGroup string
	// Runners are the repository's registered runners; RunnersKnown is false
	// when they could not be listed.
	Runners      []core.GitHubRunner
	RunnersKnown bool
	// Variables are the repository's Actions variables; VariablesKnown is
	// false when they could not be listed.
	Variables      map[string]string
	VariablesKnown bool
	// CutoverVariable is toggled by cutover/rollback; both states are
	// evaluated.
	CutoverVariable string
	// IgnoreJobs is spec.ignoreJobs ("file.yml:job" or "file.yml:*").
	IgnoreJobs []string
}

// WorkflowReport is the result of AnalyzeWorkflows.
type WorkflowReport struct {
	Jobs     []JobReport
	Findings []v1alpha1.Finding
	// Infos describes each job ("file.yml:job" key) for the console and
	// the controller's job filter. Never nil.
	Infos []core.JobInfo
}

// Errors counts error-severity findings.
func (r WorkflowReport) Errors() int {
	n := 0
	for _, f := range r.Findings {
		if f.Severity == v1alpha1.SeverityError {
			n++
		}
	}
	return n
}

// LanternJobs counts jobs that can land on Lantern.
func (r WorkflowReport) LanternJobs() int {
	n := 0
	for _, j := range r.Jobs {
		if j.Class == JobLantern || j.Class == JobMixed {
			n++
		}
	}
	return n
}

// maxCallDepth bounds nested local reusable workflows (GitHub allows 10).
const maxCallDepth = 10

var hostedLabelRe = regexp.MustCompile(`(?i)^(ubuntu|windows|macos)-[a-z0-9._-]+$`)

type analyzer struct {
	in     WorkflowInput
	ours   map[string]bool
	files  map[string][]byte
	parsed map[string]*actionlint.Workflow

	order   []string
	records map[string]*jobRecord
	report  WorkflowReport
	seen    map[string]bool // finding dedupe
}

type jobRecord struct {
	JobReport
	targets []target
	remote  string
	// caller marks a job that only calls a local reusable workflow; the
	// callee's jobs are reported instead.
	caller bool
	// broken marks a call to a local reusable workflow that could not be
	// followed (already reported).
	broken bool

	// Facts for JobInfo.
	name        string   // `name:` as written ("" = none)
	rawRunsOn   []string // runs-on as written
	environment bool     // uses environment:
	root        string   // top-level workflow the job was reached from
}

// AnalyzeWorkflows lints workflow files and classifies every job by where
// its runs-on sends it. files is keyed by file name ("ci.yml").
func AnalyzeWorkflows(files map[string][]byte, in WorkflowInput) WorkflowReport {
	a := analyze(files, in)
	a.checkCompetingRunners()
	a.report.Infos = a.jobInfos()
	return a.report
}

// analyze parses, lints, resolves and classifies every job.
func analyze(files map[string][]byte, in WorkflowInput) *analyzer {
	a := &analyzer{
		in:      in,
		ours:    map[string]bool{"self-hosted": true},
		files:   files,
		parsed:  map[string]*actionlint.Workflow{},
		records: map[string]*jobRecord{},
		seen:    map[string]bool{},
	}
	for _, l := range in.OurLabels {
		a.ours[strings.ToLower(l)] = true
	}

	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, n := range names {
		a.lint(n, files[n])
		if wf, _ := actionlint.Parse(files[n]); wf != nil {
			a.parsed[n] = wf
		}
	}

	for _, world := range a.worlds() {
		for _, n := range names {
			wf := a.parsed[n]
			if wf == nil || onlyWorkflowCall(wf) {
				continue
			}
			a.walk(n, wf, []*value{nil}, "", world, []string{n})
		}
	}

	for _, key := range a.order {
		a.classify(a.records[key])
	}
	return a
}

// worlds returns the vars contexts to evaluate: one with the cutover
// variable set to Lantern's labels and one with it unset, so a job written
// for cutover shows both destinations.
func (a *analyzer) worlds() []*value {
	base := map[string]value{}
	for k, v := range a.in.Variables {
		base[strings.ToLower(k)] = vStr(v)
	}
	mk := func(cutover *value) *value {
		m := make(map[string]value, len(base)+1)
		for k, v := range base {
			m[k] = v
		}
		if cutover != nil {
			m[strings.ToLower(a.in.CutoverVariable)] = *cutover
		}
		// Open: a name missing here may be an organization or environment
		// variable, so it evaluates to unknown rather than ''.
		v := vOpenObj(m)
		v.why = "vars"
		return &v
	}
	if a.in.CutoverVariable == "" {
		return []*value{mk(nil)}
	}
	labels, _ := json.Marshal(a.in.OurLabels)
	on, off := vStr(string(labels)), vStr("")
	return []*value{mk(&on), mk(&off)}
}

func onlyWorkflowCall(wf *actionlint.Workflow) bool {
	if len(wf.On) == 0 {
		return false
	}
	for _, e := range wf.On {
		if _, ok := e.(*actionlint.WorkflowCallEvent); !ok {
			return false
		}
	}
	return true
}

func sortedJobs(wf *actionlint.Workflow) []*actionlint.Job {
	jobs := make([]*actionlint.Job, 0, len(wf.Jobs))
	for _, j := range wf.Jobs {
		if j != nil && j.ID != nil {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(i, k int) bool { return line(jobs[i].Pos) < line(jobs[k].Pos) })
	return jobs
}

func line(p *actionlint.Pos) int {
	if p == nil {
		return 0
	}
	return p.Line
}

func (a *analyzer) record(file string, job *actionlint.Job, via string) *jobRecord {
	key := file + "\x00" + strings.ToLower(job.ID.Value) + "\x00" + via
	if r, ok := a.records[key]; ok {
		return r
	}
	r := &jobRecord{JobReport: JobReport{File: file, Job: job.ID.Value, Line: line(job.Pos), Via: via}}
	if job.Name != nil {
		r.name = job.Name.Value
	}
	r.environment = job.Environment != nil
	r.rawRunsOn = rawRunsOn(job.RunsOn)
	a.records[key] = r
	a.order = append(a.order, key)
	return r
}

func (a *analyzer) ignored(file, job string) bool {
	for _, e := range a.in.IgnoreJobs {
		f, j, ok := strings.Cut(e, ":")
		if !ok || f != file {
			continue
		}
		if j == "*" || strings.EqualFold(j, job) {
			return true
		}
	}
	return false
}

// walk resolves every job of wf. inputs are the possible inputs objects of
// a called reusable workflow (nil = not called, inputs unknown).
func (a *analyzer) walk(file string, wf *actionlint.Workflow, inputs []*value, via string, vars *value, stack []string) {
	for _, job := range sortedJobs(wf) {
		rec := a.record(file, job, via)
		if rec.root == "" && len(stack) > 0 {
			rec.root = stack[0]
		}
		if a.ignored(file, job.ID.Value) {
			rec.Class = JobIgnored
			continue
		}
		loc := jobLocation(file, job.ID.Value, line(job.Pos))

		for _, in := range inputs {
			sc := scope{vars: vars, inputs: in}
			combos := matrixCombos(job.Strategy, sc)
			var matrices []*value
			if combos == nil {
				matrices = []*value{nil}
			}
			for i := range combos {
				matrices = append(matrices, &combos[i])
			}

			if job.WorkflowCall != nil && job.WorkflowCall.Uses != nil {
				a.walkCall(rec, job, loc, file, matrices, sc, stack)
				continue
			}
			for _, m := range matrices {
				sc.matrix = m
				if m != nil && m.k == kUnknown {
					rec.targets = addTarget(rec.targets, target{unresolved: m.why})
					continue
				}
				for _, t := range resolveRunsOn(job.RunsOn, sc) {
					rec.targets = addTarget(rec.targets, t)
				}
			}
		}
	}
}

func (a *analyzer) walkCall(rec *jobRecord, job *actionlint.Job, loc, file string, matrices []*value, sc scope, stack []string) {
	uses := strings.TrimSpace(job.WorkflowCall.Uses.Value)
	if !strings.HasPrefix(uses, "./") {
		rec.Class = JobRemote
		rec.remote = uses
		return
	}
	rec.broken = true
	callee := path.Base(uses)
	if path.Dir(strings.TrimPrefix(uses, "./")) != ".github/workflows" {
		a.add(v1alpha1.SeverityWarning, "ReusableWorkflowPath", loc,
			fmt.Sprintf("calls %s, which is not in .github/workflows", uses),
			"Move the reusable workflow into .github/workflows/; GitHub only runs reusable workflows from there.")
		return
	}
	if len(stack) >= maxCallDepth {
		a.add(v1alpha1.SeverityWarning, "ReusableWorkflowDepth", loc,
			fmt.Sprintf("reusable workflows nest deeper than %d levels; stopped analysing at %s", maxCallDepth, uses),
			"Flatten the reusable workflow chain; GitHub rejects deeper nesting.")
		return
	}
	for _, s := range stack {
		if s == callee {
			a.add(v1alpha1.SeverityWarning, "ReusableWorkflowCycle", loc,
				fmt.Sprintf("calls %s, which is already being called (%s)", callee, strings.Join(append(stack, callee), " → ")),
				"Remove the cycle; GitHub rejects recursive reusable workflow calls.")
			return
		}
	}
	cw := a.parsed[callee]
	if cw == nil {
		if _, exists := a.files[callee]; !exists {
			a.add(v1alpha1.SeverityWarning, "MissingReusableWorkflow", loc,
				fmt.Sprintf("calls %s, which does not exist on the analysed branch", uses),
				fmt.Sprintf("Add .github/workflows/%s or fix the `uses:` path.", callee))
		}
		return
	}
	rec.broken = false
	rec.caller = true
	via := loc
	for _, m := range matrices {
		callSc := sc
		callSc.matrix = m
		a.walk(callee, cw, a.callInputs(job.WorkflowCall, cw, callSc), via, sc.vars, append(stack, callee))
	}
}

// callInputs evaluates a reusable workflow's inputs: the caller's `with:`
// values in the caller's scope, else the declared defaults.
func (a *analyzer) callInputs(call *actionlint.WorkflowCall, callee *actionlint.Workflow, sc scope) []*value {
	ev, ok := callee.FindWorkflowCallEvent()
	if !ok {
		return []*value{nil}
	}
	objs := []map[string]value{{}}
	for _, in := range ev.Inputs {
		var vals valueSet
		if w, ok := call.Inputs[in.ID]; ok && w.Value != nil {
			vals = evalTemplate(w.Value.Value, sc)
		} else if in.Default != nil {
			vals = evalTemplate(in.Default.Value, scope{vars: sc.vars})
		} else {
			vals = valueSet{vStr("")}
		}
		var next []map[string]value
		for _, o := range objs {
			for _, v := range vals {
				n := make(map[string]value, len(o)+1)
				for k, x := range o {
					n[k] = x
				}
				n[in.ID] = v
				next = append(next, n)
				if len(next) >= maxValues {
					break
				}
			}
		}
		objs = next
	}
	out := make([]*value, len(objs))
	for i, o := range objs {
		v := vObj(o)
		out[i] = &v
	}
	return out
}

func jobLocation(file, job string, ln int) string {
	return fmt.Sprintf("%s:%d job %s", file, ln, job)
}

func (r *jobRecord) location() string {
	loc := jobLocation(r.File, r.Job, r.Line)
	if r.Via != "" {
		loc += " (called from " + r.Via + ")"
	}
	return loc
}

type targetClass int

const (
	tLantern targetClass = iota
	tHosted
	tOther
	tUnresolved
)

func (a *analyzer) targetClass(t target) targetClass {
	if t.unresolved != "" {
		return tUnresolved
	}
	group := a.in.RunnerGroup
	if group == "" {
		group = "default"
	}
	if t.group != "" && !strings.EqualFold(t.group, group) {
		return tOther
	}
	selfHosted, hosted := false, false
	subset := true
	for _, l := range t.labels {
		ll := strings.ToLower(l)
		if ll == "self-hosted" {
			selfHosted = true
		}
		if hostedLabelRe.MatchString(ll) {
			hosted = true
		}
		if !a.ours[ll] {
			subset = false
		}
	}
	switch {
	case subset:
		return tLantern
	case hosted && !selfHosted:
		return tHosted
	default:
		return tOther
	}
}

func formatTarget(t target) string {
	if t.unresolved != "" {
		return "unresolved: " + displayWhy(t.unresolved)
	}
	s := "[" + strings.Join(t.labels, ", ") + "]"
	if t.group != "" {
		s = "group " + t.group + " " + s
	}
	return s
}

// displayWhy restores conventional casing for variable names, which the
// expression parser lower-cases.
func displayWhy(why string) string {
	if rest, ok := strings.CutPrefix(why, "vars."); ok {
		return "vars." + strings.ToUpper(rest)
	}
	return why
}

func (a *analyzer) classify(r *jobRecord) {
	if r.caller {
		return
	}
	defer func() { a.report.Jobs = append(a.report.Jobs, r.JobReport) }()
	for _, t := range r.targets {
		r.Targets = append(r.Targets, formatTarget(t))
	}
	switch {
	case r.Class == JobIgnored:
		return
	case r.broken:
		r.Class = JobUnresolved
		return
	case r.Class == JobRemote:
		a.add(v1alpha1.SeverityInfo, "RemoteReusableWorkflow", r.location(),
			fmt.Sprintf("calls %s in another repository; its jobs' runs-on cannot be checked here", r.remote),
			fmt.Sprintf("Make sure that workflow's runs-on uses labels from %s, or add %q to spec.ignoreJobs.", a.oursList(), r.File+":"+r.Job))
		return
	}

	byClass := map[targetClass][]target{}
	for _, t := range r.targets {
		c := a.targetClass(t)
		byClass[c] = append(byClass[c], t)
	}
	loc := r.location()
	ignoreHint := fmt.Sprintf("add %q to spec.ignoreJobs", r.File+":"+r.Job)

	switch {
	case len(r.targets) == 0:
		r.Class = JobUnresolved
		a.add(v1alpha1.SeverityWarning, "UnresolvedRunsOn", loc, "no runs-on could be evaluated for this job", "Check the job's runs-on, or "+ignoreHint+".")

	case len(byClass[tLantern]) == len(r.targets):
		r.Class = JobLantern

	case len(byClass[tLantern]) > 0:
		r.Class = JobMixed
		if len(byClass[tHosted])+len(byClass[tUnresolved]) > 0 {
			a.add(v1alpha1.SeverityInfo, "ConditionalRunner", loc,
				fmt.Sprintf("runs on Lantern (%s) or elsewhere (%s) depending on its matrix, repository variables or event data",
					joinTargets(byClass[tLantern]), joinTargets(nonLantern(byClass))),
				"No action needed. Lantern serves the evaluations that select its labels.")
		}
		// Matrix legs and taken branches that need other runners still
		// queue if nobody serves them.
		for _, t := range byClass[tOther] {
			a.checkServed(loc, ignoreHint, t, r.looksLikeDeploy())
		}

	case len(byClass[tUnresolved]) > 0:
		r.Class = JobUnresolved
		for _, t := range byClass[tUnresolved] {
			a.add(v1alpha1.SeverityWarning, "UnresolvedRunsOn", loc,
				fmt.Sprintf("runs-on depends on %s, which preflight cannot evaluate%s", displayWhy(t.unresolved), a.unknownHint(t.unresolved)),
				fmt.Sprintf("Make it resolve to labels from %s to run on Lantern, or %s if it is served elsewhere.", a.oursList(), ignoreHint))
		}

	case len(byClass[tOther]) == 0:
		r.Class = JobGitHubHosted
		fallback := byClass[tHosted][0].labels[0]
		v := a.in.CutoverVariable
		fix := fmt.Sprintf("Leave it to keep it on GitHub. To move it to Lantern, change it to `runs-on: ${{ fromJSON(vars.%s || '[\"%s\"]') }}` and run `lanternctl cutover %s`.", v, fallback, a.in.RepoName)
		if v == "" {
			fix = fmt.Sprintf("Leave it to keep it on GitHub, or change runs-on to labels from %s.", a.oursList())
		}
		a.add(v1alpha1.SeverityWarning, "HostedLabel", loc,
			fmt.Sprintf("runs on %s, so it stays on GitHub-hosted runners", joinTargets(byClass[tHosted])), fix)

	default:
		r.Class = JobOtherSelfHosted
		for _, t := range byClass[tOther] {
			a.checkServed(loc, ignoreHint, t, r.looksLikeDeploy())
		}
	}
}

func nonLantern(byClass map[targetClass][]target) []target {
	var out []target
	for _, c := range []targetClass{tHosted, tOther, tUnresolved} {
		out = append(out, byClass[c]...)
	}
	return out
}

func joinTargets(ts []target) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = formatTarget(t)
	}
	return strings.Join(parts, " or ")
}

func (a *analyzer) oursList() string {
	return "spec.labels [" + strings.Join(a.in.OurLabels, ", ") + "]"
}

func (a *analyzer) unknownHint(why string) string {
	if strings.HasPrefix(why, "vars.") {
		if a.in.VariablesKnown {
			return " (it is not a repository variable; it may be an organization or environment variable)"
		}
		return " (repository variables could not be read)"
	}
	return ""
}

// checkServed reports whether some runner other than Lantern serves t.
// deploy marks deploy jobs, which Lantern never runs: a missing runner for
// one is a warning about the repository's deploy setup, not a problem that
// blocks onboarding.
func (a *analyzer) checkServed(loc, ignoreHint string, t target, deploy bool) {
	desc := formatTarget(t)
	missing := a.missingLabels(t)
	addLabels := ""
	if len(missing) > 0 {
		addLabels = fmt.Sprintf("add %s to spec.labels if Lantern should run it, ", strings.Join(missing, ", "))
	}
	if t.group != "" {
		a.add(v1alpha1.SeverityWarning, "OtherRunnerGroup", loc,
			fmt.Sprintf("targets runner %s; preflight cannot see runner groups", desc),
			fmt.Sprintf("Make sure a runner in group %q serves it, set spec.runnerGroup to %q if Lantern should, or %s.", t.group, t.group, ignoreHint))
		return
	}
	if !a.in.RunnersKnown {
		a.add(v1alpha1.SeverityWarning, "RunnersUnknown", loc,
			fmt.Sprintf("needs %s, which Lantern does not register, and the repository's runners could not be listed to check who serves it", desc),
			"Grant Administration: read so preflight can list runners, "+addLabels+"or "+ignoreHint+".")
		return
	}
	var online, offline []string
	for _, rn := range a.in.Runners {
		if !hasAll(rn.Labels, t.labels) {
			continue
		}
		if strings.EqualFold(rn.Status, "online") {
			online = append(online, rn.Name)
		} else {
			offline = append(offline, rn.Name)
		}
	}
	switch {
	case len(online) > 0:
		a.add(v1alpha1.SeverityInfo, "ServedElsewhere", loc,
			fmt.Sprintf("needs %s, served by other runners (%s), not Lantern", desc, strings.Join(online, ", ")),
			"No action needed; "+ignoreHint+" to silence this.")
	case len(offline) > 0:
		a.add(v1alpha1.SeverityWarning, "RunnerOffline", loc,
			fmt.Sprintf("needs %s; only offline runners (%s) have these labels, so it will queue until one comes back", desc, strings.Join(offline, ", ")),
			"Bring the runner back online, "+addLabels+"or "+ignoreHint+".")
	case deploy:
		a.add(v1alpha1.SeverityWarning, "DeployRunnerMissing", loc,
			fmt.Sprintf("needs %s, and no runner registered to this repository has these labels, so this deploy job waits up to 24h and then fails. That is already the case today; Lantern doesn't run deploy jobs", desc),
			fmt.Sprintf("Register a runner with these labels for this repository on the host it deploys to (repository Settings → Actions → Runners → New self-hosted runner). Runners registered to another repository can't serve it. Or %s to silence this.", ignoreHint))
	default:
		a.add(v1alpha1.SeverityError, "NoRunnerForLabels", loc,
			fmt.Sprintf("needs %s, which no registered runner provides, so it will queue for up to 24h and then fail", desc),
			"Register a runner with these labels, "+addLabels+"or "+ignoreHint+" if it is served elsewhere.")
	}
}

func (a *analyzer) missingLabels(t target) []string {
	var out []string
	for _, l := range t.labels {
		if !a.ours[strings.ToLower(l)] {
			out = append(out, l)
		}
	}
	return out
}

func hasAll(have, want []string) bool {
	set := make(map[string]bool, len(have))
	for _, h := range have {
		set[strings.ToLower(h)] = true
	}
	for _, w := range want {
		if !set[strings.ToLower(w)] {
			return false
		}
	}
	return true
}

// checkCompetingRunners points out online non-Lantern runners that also
// match Lantern jobs: until they are removed, GitHub may hand jobs to them.
func (a *analyzer) checkCompetingRunners() {
	if !a.in.RunnersKnown {
		return
	}
	for _, key := range a.order {
		r := a.records[key]
		if r.Class != JobLantern && r.Class != JobMixed {
			continue
		}
		for _, t := range r.targets {
			if a.targetClass(t) != tLantern {
				continue
			}
			var names []string
			for _, rn := range a.in.Runners {
				if strings.EqualFold(rn.Status, "online") && hasAll(rn.Labels, t.labels) && !a.isLanternRunner(rn) {
					names = append(names, rn.Name)
				}
			}
			if len(names) == 0 {
				continue
			}
			a.add(v1alpha1.SeverityInfo, "CompetingRunners", "",
				fmt.Sprintf("online runners %s also match %s, so GitHub may send those jobs to them instead of Lantern", strings.Join(names, ", "), formatTarget(t)),
				"Expected while running in shadow. Stop and remove those runners (Settings → Actions → Runners) once Lantern is trusted.")
		}
	}
}

// isLanternRunner recognises Lantern's own runners by their name prefix
// (runner IDs are lnt-<repo>-<hex>, see SPEC.md).
func (a *analyzer) isLanternRunner(r core.GitHubRunner) bool {
	return strings.HasPrefix(r.Name, "lnt-")
}

func (a *analyzer) add(sev v1alpha1.Severity, code, loc, msg, fix string) {
	key := code + "\x00" + loc + "\x00" + msg
	if a.seen[key] {
		return
	}
	a.seen[key] = true
	a.report.Findings = append(a.report.Findings, v1alpha1.Finding{
		Severity: sev,
		Check:    v1alpha1.CondWorkflowsCompatible,
		Code:     code,
		Location: loc,
		Message:  msg,
		Fix:      fix,
	})
}

// lint runs actionlint on one file. Syntax errors mean GitHub rejects the
// file, so they are errors; other rules flag real but runner-independent
// problems and are warnings. Unknown runner labels are left to our own
// resolver, which knows which runners actually exist.
func (a *analyzer) lint(name string, src []byte) {
	labels := append([]string(nil), a.in.OurLabels...)
	for _, r := range a.in.Runners {
		labels = append(labels, r.Labels...)
	}
	cfg := &actionlint.Config{}
	cfg.SelfHostedRunner.Labels = labels
	linter, err := actionlint.NewLinter(io.Discard, &actionlint.LinterOptions{
		OnRulesCreated: func(rules []actionlint.Rule) []actionlint.Rule {
			for _, r := range rules {
				r.SetConfig(cfg)
			}
			return rules
		},
	})
	if err != nil {
		a.add(v1alpha1.SeverityWarning, "LintUnavailable", name, "actionlint could not start: "+err.Error(), "Report this as a Lantern bug.")
		return
	}
	// "<stdin>" keeps actionlint from looking for a project on local disk.
	errs, err := linter.Lint("<stdin>", src, nil)
	if err != nil {
		a.add(v1alpha1.SeverityWarning, "LintFailed", name, "actionlint failed: "+err.Error(), "Report this as a Lantern bug.")
		return
	}
	for _, e := range errs {
		if e.Kind == "runner-label" && strings.Contains(e.Message, "is unknown") {
			continue
		}
		loc := fmt.Sprintf("%s:%d:%d", name, e.Line, e.Column)
		if e.Kind == "syntax-check" {
			a.add(v1alpha1.SeverityError, "WorkflowSyntax", loc, e.Message,
				"Fix the workflow file; GitHub rejects it as written (see https://docs.github.com/actions/reference/workflow-syntax-for-github-actions).")
			continue
		}
		a.add(v1alpha1.SeverityWarning, "WorkflowLint", loc, fmt.Sprintf("%s [%s]", e.Message, e.Kind),
			"Fix the workflow as actionlint suggests; this does not block onboarding.")
	}
}
