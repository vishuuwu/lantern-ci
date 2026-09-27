package preflight

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/rhysd/actionlint"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// JobKey is the "workflow-file.yml:job-id" key used by spec.jobs and
// spec.ignoreJobs.
func JobKey(file, job string) string { return file + ":" + job }

// rawRunsOn renders a job's runs-on as written, for jobs whose runs-on
// cannot be resolved.
func rawRunsOn(r *actionlint.Runner) []string {
	if r == nil {
		return []string{}
	}
	var out []string
	if r.Group != nil {
		out = append(out, "group: "+r.Group.Value)
	}
	if r.LabelsExpr != nil {
		return append(out, r.LabelsExpr.Value)
	}
	for _, l := range r.Labels {
		if l != nil {
			out = append(out, l.Value)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

var deployWord = regexp.MustCompile(`(?i)deploy|release`)

// looksLikeDeploy flags jobs that should rarely move to a shared CI host:
// their name, id or file mentions deploy or release, or they use a GitHub
// environment.
func (r *jobRecord) looksLikeDeploy() bool {
	return r.environment || deployWord.MatchString(r.name) || deployWord.MatchString(r.Job) || deployWord.MatchString(r.File)
}

// triggers returns the sorted event names of workflow file.
func (a *analyzer) triggers(file string) []string {
	out := []string{}
	wf := a.parsed[file]
	if wf == nil {
		return out
	}
	seen := map[string]bool{}
	for _, e := range wf.On {
		if e == nil {
			continue
		}
		n := e.EventName()
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// classRank orders classes when one key was reached through several
// callers: the most useful verdict for the console wins.
var classRank = map[string]int{
	v1alpha1.JobClassLantern:    0,
	v1alpha1.JobClassUnresolved: 1,
	v1alpha1.JobClassUnserved:   2,
	v1alpha1.JobClassElsewhere:  3,
	v1alpha1.JobClassHosted:     4,
	v1alpha1.JobClassIgnored:    5,
}

// jobInfos turns the classified records into one JobInfo per job key, in
// file then line order.
func (a *analyzer) jobInfos() []core.JobInfo {
	out := []core.JobInfo{}
	index := map[string]int{}
	for _, key := range a.order {
		r := a.records[key]
		if r.caller {
			continue
		}
		info := a.jobInfo(r)
		k := strings.ToLower(info.Key)
		if i, ok := index[k]; ok {
			if classRank[info.Class] < classRank[out[i].Class] {
				info.Deploy = info.Deploy || out[i].Deploy
				out[i] = info
			}
			continue
		}
		index[k] = len(out)
		out = append(out, info)
	}
	return out
}

func (a *analyzer) jobInfo(r *jobRecord) core.JobInfo {
	info := core.JobInfo{
		Key:      JobKey(r.File, r.Job),
		Workflow: r.File,
		JobID:    r.Job,
		Name:     r.name,
		RunsOn:   r.rawRunsOn,
		Deploy:   r.looksLikeDeploy(),
		Triggers: a.triggers(r.root),
	}
	if info.RunsOn == nil {
		info.RunsOn = []string{}
	}
	byClass := map[targetClass][]target{}
	for _, t := range r.targets {
		c := a.targetClass(t)
		byClass[c] = append(byClass[c], t)
	}
	ignoreFix := fmt.Sprintf("If it is served elsewhere on purpose, add %q to spec.ignoreJobs.", info.Key)

	switch r.Class {
	case JobIgnored:
		info.Class = v1alpha1.JobClassIgnored
		info.Message = "Listed in spec.ignoreJobs; Lantern leaves it to other runners."

	case JobLantern, JobMixed:
		info.Class = v1alpha1.JobClassLantern
		info.RunsOn = labelsOf(byClass[tLantern][0])
		info.Message = "Runs on Lantern: " + formatTarget(byClass[tLantern][0]) + "."
		if r.Class == JobMixed {
			info.Message = fmt.Sprintf("Runs on Lantern (%s) or elsewhere (%s), depending on its matrix, variables or event.",
				joinTargets(byClass[tLantern]), joinTargets(nonLantern(byClass)))
		}

	case JobGitHubHosted:
		info.Class = v1alpha1.JobClassHosted
		hosted := byClass[tHosted][0]
		info.RunsOn = labelsOf(hosted)
		info.Message = "Runs on GitHub-hosted runners (" + joinTargets(byClass[tHosted]) + "); Lantern never edits the repository."
		info.Snippet = a.hostedSnippet(hosted)
		if a.in.CutoverVariable != "" {
			info.Fix = fmt.Sprintf("To move it to Lantern, change its runs-on to the line shown and commit it; it keeps running on GitHub until `lanternctl cutover %s` sets vars.%s.", a.in.RepoName, a.in.CutoverVariable)
		} else {
			info.Fix = "To move it to Lantern, change its runs-on to the line shown and commit it."
		}

	case JobOtherSelfHosted:
		t := byClass[tOther][0]
		info.RunsOn = labelsOf(t)
		served, msg := a.servedBy(byClass[tOther])
		info.Message = msg
		if served {
			info.Class = v1alpha1.JobClassElsewhere
			info.Fix = "No action needed. " + ignoreFix
		} else {
			info.Class = v1alpha1.JobClassUnserved
			info.Fix = fmt.Sprintf("Register a runner with these labels, or add %q to spec.ignoreJobs if it is served elsewhere.", info.Key)
		}

	default: // JobUnresolved, JobRemote, broken calls
		info.Class = v1alpha1.JobClassUnresolved
		switch {
		case r.Class == JobRemote:
			info.RunsOn = []string{}
			info.Message = fmt.Sprintf("Calls %s in another repository; its runs-on cannot be checked here.", r.remote)
			info.Fix = ignoreFix
		case len(byClass[tUnresolved]) > 0:
			why := displayWhy(byClass[tUnresolved][0].unresolved)
			info.Message = fmt.Sprintf("runs-on depends on %s, which preflight cannot evaluate%s.", why, a.unknownHint(byClass[tUnresolved][0].unresolved))
			info.Fix = fmt.Sprintf("Make it resolve to labels from %s to run on Lantern. %s", a.oursList(), ignoreFix)
		default:
			info.Message = "runs-on could not be evaluated."
			info.Fix = "Check the job's runs-on. " + ignoreFix
		}
	}
	return info
}

func labelsOf(t target) []string {
	if len(t.labels) == 0 {
		return []string{}
	}
	return append([]string(nil), t.labels...)
}

// hostedSnippet is the one-line runs-on that keeps a hosted job on GitHub
// until the cutover variable is set, then moves it to Lantern.
func (a *analyzer) hostedSnippet(t target) string {
	if a.in.CutoverVariable == "" {
		return "runs-on: [" + strings.Join(a.in.OurLabels, ", ") + "]"
	}
	fallback, _ := json.Marshal(t.labels)
	return fmt.Sprintf("runs-on: ${{ fromJSON(vars.%s || '%s') }}", a.in.CutoverVariable, fallback)
}

// servedBy reports whether some other runner serves every target, with a
// one-line explanation.
func (a *analyzer) servedBy(ts []target) (bool, string) {
	desc := joinTargets(ts)
	for _, t := range ts {
		if t.group != "" {
			return true, fmt.Sprintf("Needs %s; preflight cannot see runner groups, so it assumes that group serves it.", desc)
		}
	}
	if !a.in.RunnersKnown {
		return true, fmt.Sprintf("Needs %s, which Lantern does not register; the repository's runners could not be listed to check who serves it.", desc)
	}
	var online []string
	offline := false
	for _, t := range ts {
		found := false
		for _, rn := range a.in.Runners {
			if !hasAll(rn.Labels, t.labels) {
				continue
			}
			if strings.EqualFold(rn.Status, "online") {
				online = append(online, rn.Name)
				found = true
			} else {
				offline = true
			}
		}
		if !found {
			if offline {
				return false, fmt.Sprintf("Needs %s; only offline runners have these labels, so it queues until one comes back.", desc)
			}
			return false, fmt.Sprintf("Needs %s, which no registered runner provides, so it queues and then fails.", desc)
		}
	}
	return true, fmt.Sprintf("Needs %s, served by other runners (%s).", desc, strings.Join(dedupe(online), ", "))
}

func dedupe(ss []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

var inferableLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// InferLabels picks the labels a new repository should register: the most
// common self-hosted label set among its (non-deploy) jobs, e.g.
// [self-hosted, lighthouse-ci], or DefaultLabels when there is none.
// Ties go to the set seen first (files by name, jobs by line).
func InferLabels(files map[string][]byte, vars map[string]string) []string {
	a := analyze(files, WorkflowInput{Variables: vars, VariablesKnown: vars != nil})
	type cand struct {
		labels []string
		count  int
		order  int
	}
	cands := map[string]*cand{}
	for _, key := range a.order {
		r := a.records[key]
		if r.caller || r.Class == JobIgnored || r.Class == JobRemote || r.looksLikeDeploy() {
			continue
		}
		seen := map[string]bool{}
		for _, t := range r.targets {
			labels, ok := selfHostedSet(t)
			if !ok {
				continue
			}
			k := labelSetKey(labels)
			if seen[k] {
				continue
			}
			seen[k] = true
			c := cands[k]
			if c == nil {
				c = &cand{labels: labels, order: len(cands)}
				cands[k] = c
			}
			c.count++
		}
	}
	var best *cand
	for _, c := range cands {
		if best == nil || c.count > best.count || (c.count == best.count && c.order < best.order) {
			best = c
		}
	}
	if best == nil {
		return append([]string(nil), DefaultLabels...)
	}
	return best.labels
}

// selfHostedSet returns t's labels with self-hosted first when t can be a
// Lantern scale set: resolved, no runner group, includes self-hosted and at
// least one other valid, non-GitHub-hosted label.
func selfHostedSet(t target) ([]string, bool) {
	if t.unresolved != "" || t.group != "" {
		return nil, false
	}
	selfHosted := false
	out := []string{"self-hosted"}
	for _, l := range t.labels {
		if strings.EqualFold(l, "self-hosted") {
			selfHosted = true
			continue
		}
		if !inferableLabel.MatchString(l) || v1alpha1.IsGitHubHostedLabel(l) || hostedLabelRe.MatchString(l) {
			return nil, false
		}
		out = append(out, l)
	}
	return out, selfHosted && len(out) > 1
}

func labelSetKey(labels []string) string {
	ls := make([]string, len(labels))
	for i, l := range labels {
		ls[i] = strings.ToLower(l)
	}
	sort.Strings(ls)
	return strings.Join(ls, ",")
}
