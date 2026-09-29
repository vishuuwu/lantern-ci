package v1alpha1

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// MaxNameLength bounds metadata.name so that runner IDs
// ("lnt-<name[:20]>-<8 hex>") and derived host paths stay short.
const MaxNameLength = 40

// FieldError is one invalid field, addressed with a Kubernetes-style path
// such as "spec.labels[2]".
type FieldError struct {
	Field  string `json:"field"`
	Value  string `json:"value,omitempty"`
	Detail string `json:"detail"`
}

func (e FieldError) Error() string {
	if e.Value != "" {
		return fmt.Sprintf("%s: invalid value %q: %s", e.Field, e.Value, e.Detail)
	}
	return fmt.Sprintf("%s: %s", e.Field, e.Detail)
}

// ValidationError aggregates every FieldError found in one resource so the
// user can fix them all at once. Use errors.As to detect it.
type ValidationError struct {
	Name   string       `json:"name,omitempty"`
	Errors []FieldError `json:"errors"`
}

func (e *ValidationError) Error() string {
	msgs := make([]string, len(e.Errors))
	for i, fe := range e.Errors {
		msgs[i] = fe.Error()
	}
	subject := "Repository"
	if e.Name != "" {
		subject = fmt.Sprintf("Repository %q", e.Name)
	}
	return fmt.Sprintf("%s is invalid: %s", subject, strings.Join(msgs, "; "))
}

var (
	dns1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// GitHub logins: alphanumerics and single hyphens, not at either end.
	githubOwner = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9]|-[A-Za-z0-9])*$`)
	githubRepo  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// credentialRef doubles as a file name under the credentials directory.
	credentialRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	runnerLabel   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	envName       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	workflowFile  = regexp.MustCompile(`^[A-Za-z0-9._-]+\.ya?ml$`)
	jobID         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	// Labels GitHub assigns to its hosted runners, e.g. ubuntu-latest,
	// ubuntu-24.04-arm, windows-2022, macos-15-xlarge.
	hostedLabel = regexp.MustCompile(`(?i)^(ubuntu|windows|macos)-(latest|\d+(\.\d+)?)(-(arm|arm64|intel|large|xlarge))?$`)
)

// reservedEnvPrefixes are set by Lantern itself and must not be overridden
// from spec.env (e.g. LANTERN_DOCKERD or the JIT config).
var reservedEnvPrefixes = []string{"LANTERN_", "ACTIONS_RUNNER_"}

const (
	maxCredentialRefLen = 63
	maxLabelLen         = 100
	maxOwnerLen         = 39
	maxRepoLen          = 100
)

// IsGitHubHostedLabel reports whether label names a GitHub-hosted runner
// image. Such labels must never be registered by a self-hosted runner,
// otherwise jobs meant for GitHub would land here.
func IsGitHubHostedLabel(label string) bool {
	return hostedLabel.MatchString(label)
}

// ValidateCredentialRef checks a credential reference name.
func ValidateCredentialRef(ref string) error {
	switch {
	case ref == "":
		return fmt.Errorf("must not be empty")
	case len(ref) > maxCredentialRefLen:
		return fmt.Errorf("must be at most %d characters", maxCredentialRefLen)
	case !credentialRef.MatchString(ref) || strings.Contains(ref, ".."):
		return fmt.Errorf("must start with a letter or digit and contain only letters, digits, '.', '_' or '-'")
	}
	return nil
}

// ValidateName checks metadata.name: a DNS-1123 label of at most
// MaxNameLength characters.
func ValidateName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("required")
	case len(name) > MaxNameLength:
		return fmt.Errorf("must be at most %d characters", MaxNameLength)
	case !dns1123Label.MatchString(name):
		return fmt.Errorf("must consist of lower case letters, digits and '-', and start and end with a letter or digit")
	}
	return nil
}

// ValidateGitHubRepo checks an "owner/name" repository reference.
func ValidateGitHubRepo(s string) error {
	owner, name, ok := strings.Cut(s, "/")
	switch {
	case s == "":
		return fmt.Errorf("required")
	case !ok || strings.Contains(name, "/"):
		return fmt.Errorf("must be \"owner/name\"")
	case len(owner) > maxOwnerLen || !githubOwner.MatchString(owner):
		return fmt.Errorf("owner %q is not a valid GitHub user or organization name", owner)
	case len(name) > maxRepoLen || !githubRepo.MatchString(name) || name == "." || name == "..":
		return fmt.Errorf("repository name %q may contain only letters, digits, '.', '_' and '-'", name)
	}
	return nil
}

// Validate checks a defaulted Repository (see Default) and returns a
// *ValidationError listing every problem, or nil. Status is not validated.
func Validate(r Repository) error {
	v := &validator{}
	if r.APIVersion != APIVersion {
		v.add("apiVersion", r.APIVersion, "must be %q", APIVersion)
	}
	if r.Kind != KindRepo {
		v.add("kind", r.Kind, "must be %q", KindRepo)
	}
	if err := ValidateName(r.Metadata.Name); err != nil {
		v.add("metadata.name", r.Metadata.Name, "%v", err)
	}
	validateSpec(v, r.Spec)
	if len(v.errs) == 0 {
		return nil
	}
	return &ValidationError{Name: r.Metadata.Name, Errors: v.errs}
}

func validateSpec(v *validator, s RepositorySpec) {
	if err := ValidateGitHubRepo(s.GitHub); err != nil {
		v.add("spec.github", s.GitHub, "%v", err)
	}
	if s.GitHubURL != "" {
		if u, err := url.Parse(s.GitHubURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			v.add("spec.githubURL", s.GitHubURL, "must be an absolute http(s) URL")
		}
	}
	if err := ValidateCredentialRef(s.CredentialRef); err != nil {
		v.add("spec.credentialRef", s.CredentialRef, "%v", err)
	}
	validateLabels(v, s.Labels)
	if s.RunnerGroup == "" {
		v.add("spec.runnerGroup", "", "required")
	}
	if !dns1123Label.MatchString(s.Profile) {
		v.add("spec.profile", s.Profile, "must be a profile name from the daemon config (lower case letters, digits and '-')")
	}
	if s.MaxConcurrentJobs < 0 {
		v.add("spec.maxConcurrentJobs", fmt.Sprint(s.MaxConcurrentJobs), "must be >= 0")
	}
	if strings.ContainsAny(s.Image, " \t\n") {
		v.add("spec.image", s.Image, "must not contain whitespace")
	}
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		path := fmt.Sprintf("spec.env[%s]", k)
		if !envName.MatchString(k) {
			v.add(path, "", "must be a valid environment variable name")
			continue
		}
		for _, p := range reservedEnvPrefixes {
			if strings.HasPrefix(strings.ToUpper(k), p) {
				v.add(path, "", "variables starting with %s are reserved for Lantern", p)
			}
		}
	}
	if s.Cache.MaxLeases < 0 {
		v.add("spec.cache.maxLeases", fmt.Sprint(s.Cache.MaxLeases), "must be >= 0")
	}
	if s.Cache.MaxBytes != "" {
		if _, err := ParseBytes(s.Cache.MaxBytes); err != nil {
			v.add("spec.cache.maxBytes", s.Cache.MaxBytes, "must be a size such as 40Gi")
		}
	}
	switch s.ForkPolicy {
	case ForkPolicyDeny, ForkPolicyRequireApproval, ForkPolicyAllow:
	default:
		v.add("spec.forkPolicy", string(s.ForkPolicy), "must be one of %q, %q, %q", ForkPolicyDeny, ForkPolicyRequireApproval, ForkPolicyAllow)
	}
	for i, j := range s.IgnoreJobs {
		file, job, ok := strings.Cut(j, ":")
		if !ok || !workflowFile.MatchString(file) || (job != "*" && !jobID.MatchString(job)) {
			v.add(fmt.Sprintf("spec.ignoreJobs[%d]", i), j, "must be \"<workflow>.yml:<job-id>\" or \"<workflow>.yml:*\"")
		}
	}
	validateJobs(v, s.Jobs)
	validateCanary(v, s.Canary)
	validateWarmPool(v, s.WarmPool)
	if !envName.MatchString(s.Cutover.Variable) || strings.HasPrefix(strings.ToUpper(s.Cutover.Variable), "GITHUB_") {
		v.add("spec.cutover.variable", s.Cutover.Variable, "must be a GitHub Actions variable name (letters, digits, '_'; not starting with GITHUB_)")
	}
}

func validateLabels(v *validator, labels []string) {
	if len(labels) == 0 {
		v.add("spec.labels", "", "must list at least one label")
		return
	}
	seen := make(map[string]bool, len(labels))
	for i, l := range labels {
		path := fmt.Sprintf("spec.labels[%d]", i)
		key := strings.ToLower(l) // GitHub matches labels case-insensitively
		switch {
		case len(l) > maxLabelLen || !runnerLabel.MatchString(l):
			v.add(path, l, "must start with a letter or digit and contain only letters, digits, '.', '_' or '-'")
		case IsGitHubHostedLabel(l):
			v.add(path, l, "is a GitHub-hosted runner label; registering it would steal jobs meant for GitHub")
		case seen[key]:
			v.add(path, l, "duplicate label")
		}
		seen[key] = true
	}
}

func validateJobs(v *validator, j JobsSpec) {
	switch j.NewJobs {
	case NewJobsAuto, NewJobsManual:
	default:
		v.add("spec.jobs.newJobs", string(j.NewJobs), "must be %q or %q", NewJobsAuto, NewJobsManual)
	}
	for _, list := range []struct {
		field string
		keys  []string
	}{{"spec.jobs.run", j.Run}, {"spec.jobs.known", j.Known}} {
		seen := map[string]bool{}
		for i, k := range list.keys {
			path := fmt.Sprintf("%s[%d]", list.field, i)
			if !ValidJobKey(k) {
				v.add(path, k, "must be \"<workflow>.yml:<job-id>\"")
				continue
			}
			if seen[strings.ToLower(k)] {
				v.add(path, k, "duplicate job key")
			}
			seen[strings.ToLower(k)] = true
		}
	}
}

// ValidJobKey reports whether key has the form "workflow-file.yml:job-id".
func ValidJobKey(key string) bool {
	file, job, ok := strings.Cut(key, ":")
	return ok && workflowFile.MatchString(file) && jobID.MatchString(job)
}

func validateWarmPool(v *validator, w WarmPoolSpec) {
	if w.Min < 0 {
		v.add("spec.warmPool.min", fmt.Sprint(w.Min), "must be >= 0")
	}
	if w.TTL != "" {
		if d, err := time.ParseDuration(w.TTL); err != nil || d <= 0 {
			v.add("spec.warmPool.ttl", w.TTL, "must be a positive duration such as 15m")
		}
	}
}

func validateCanary(v *validator, c CanarySpec) {
	switch c.Mode {
	case CanaryPassive, CanaryOff:
	case CanaryDispatch:
		if c.Workflow == "" {
			v.add("spec.canary.workflow", "", "required when mode is %q", CanaryDispatch)
		}
	default:
		v.add("spec.canary.mode", string(c.Mode), "must be one of %q, %q, %q", CanaryPassive, CanaryDispatch, CanaryOff)
	}
	if c.Workflow != "" && !workflowFile.MatchString(c.Workflow) {
		v.add("spec.canary.workflow", c.Workflow, "must be a workflow file name such as ci.yml")
	}
	if c.Timeout != "" {
		if d, err := time.ParseDuration(c.Timeout); err != nil || d <= 0 {
			v.add("spec.canary.timeout", c.Timeout, "must be a positive duration such as 30m")
		}
	}
}

type validator struct{ errs []FieldError }

func (v *validator) add(field, value, format string, args ...any) {
	v.errs = append(v.errs, FieldError{Field: field, Value: value, Detail: fmt.Sprintf(format, args...)})
}
