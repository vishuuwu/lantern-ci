package v1alpha1

// Built-in defaults applied when neither the daemon config nor the resource
// sets a value.
const (
	DefaultProfile        = "default"
	DefaultRunnerGroup    = "default"
	DefaultCutoverVar     = "LANTERN_RUNNER"
	DefaultGitHubURL      = "https://github.com"
	DefaultCanaryTimeout  = "30m"
	DefaultWarmPoolTTL    = "15m"
	DefaultForkPolicy     = ForkPolicyDeny
	DefaultCanaryMode     = CanaryPassive
	DefaultNewJobs        = NewJobsAuto
	defaultLabelSelfHost  = "self-hosted"
	defaultLabelLanternID = "lantern"
)

// DefaultLabels returns the labels registered when neither the resource nor
// the daemon config names any. A fresh slice is returned on every call.
func DefaultLabels() []string {
	return []string{defaultLabelSelfHost, defaultLabelLanternID}
}

// Defaults carries the daemon-level defaults (config.RepoDefaults) into
// Default without making this package depend on the daemon config.
type Defaults struct {
	// Labels used when spec.labels is empty. Empty means DefaultLabels().
	Labels []string
	// Profile used when spec.profile is empty. Empty means DefaultProfile.
	Profile string
}

// Default fills every unset optional field of r in place. It is idempotent
// and never overwrites a value the user set. MaxConcurrentJobs, Image and the
// cache sizes stay zero because their defaults are resolved by the daemon at
// run time and may change with its config.
func Default(r *Repository, d Defaults) {
	if r.APIVersion == "" {
		r.APIVersion = APIVersion
	}
	if r.Kind == "" {
		r.Kind = KindRepo
	}
	s := &r.Spec
	if s.GitHubURL == "" {
		s.GitHubURL = DefaultGitHubURL
	}
	if len(s.Labels) == 0 {
		if len(d.Labels) > 0 {
			s.Labels = append([]string(nil), d.Labels...)
		} else {
			s.Labels = DefaultLabels()
		}
	}
	if s.RunnerGroup == "" {
		s.RunnerGroup = DefaultRunnerGroup
	}
	if s.Profile == "" {
		s.Profile = d.Profile
		if s.Profile == "" {
			s.Profile = DefaultProfile
		}
	}
	if s.ForkPolicy == "" {
		s.ForkPolicy = DefaultForkPolicy
	}
	if s.Canary.Mode == "" {
		s.Canary.Mode = DefaultCanaryMode
	}
	if s.Canary.Mode != CanaryOff && s.Canary.Timeout == "" {
		s.Canary.Timeout = DefaultCanaryTimeout
	}
	if s.Cutover.Variable == "" {
		s.Cutover.Variable = DefaultCutoverVar
	}
	if s.Jobs.NewJobs == "" {
		s.Jobs.NewJobs = DefaultNewJobs
	}
	if s.WarmPool.Min > 0 && s.WarmPool.TTL == "" {
		s.WarmPool.TTL = DefaultWarmPoolTTL
	}
}
