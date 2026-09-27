// Package v1alpha1 defines the declarative Repository resource managed by
// Lantern. The shape deliberately mirrors a Kubernetes CustomResource
// (apiVersion/kind/metadata/spec/status with metav1.Condition-style
// conditions) so the same YAML can later be served by a real CRD.
package v1alpha1

import "time"

const (
	Group      = "lantern.dev"
	Version    = "v1alpha1"
	APIVersion = Group + "/" + Version
	KindRepo   = "Repository"
)

// ObjectMeta is the subset of Kubernetes ObjectMeta that Lantern honours.
type ObjectMeta struct {
	Name              string            `json:"name"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	CreationTimestamp *time.Time        `json:"creationTimestamp,omitempty"`
}

// Repository onboards one GitHub repository onto Lantern runners.
type Repository struct {
	APIVersion string           `json:"apiVersion"`
	Kind       string           `json:"kind"`
	Metadata   ObjectMeta       `json:"metadata"`
	Spec       RepositorySpec   `json:"spec"`
	Status     RepositoryStatus `json:"status,omitempty"`
}

type ForkPolicy string

const (
	// ForkPolicyDeny: preflight fails if the repo could run fork PRs on our
	// runners without maintainer approval. Default.
	ForkPolicyDeny ForkPolicy = "deny"
	// ForkPolicyRequireApproval: allowed only when the repo requires approval
	// for all outside collaborators.
	ForkPolicyRequireApproval ForkPolicy = "require-approval"
	// ForkPolicyAllow: operator accepts the risk explicitly.
	ForkPolicyAllow ForkPolicy = "allow"
)

type CanaryMode string

const (
	CanaryPassive  CanaryMode = "passive"  // wait for the first real job (default)
	CanaryDispatch CanaryMode = "dispatch" // workflow_dispatch spec.canary.workflow
	CanaryOff      CanaryMode = "off"
)

type RepositorySpec struct {
	// GitHub is "owner/name". Required.
	GitHub string `json:"github"`
	// GitHubURL overrides the server base (GHES). Default https://github.com.
	GitHubURL string `json:"githubURL,omitempty"`
	// CredentialRef names a credential stored with `lanternctl creds set`.
	CredentialRef string `json:"credentialRef"`
	// Labels the scale set registers. Jobs whose runs-on is a subset of these
	// land on Lantern. Default: ["self-hosted", "lantern"].
	Labels []string `json:"labels,omitempty"`
	// RunnerGroup is the GitHub runner group name. Default "default".
	RunnerGroup string `json:"runnerGroup,omitempty"`
	// Profile names a resource profile from the daemon config. Default "default".
	Profile string `json:"profile,omitempty"`
	// MaxConcurrentJobs caps runners for this repo. 0 = daemon default.
	MaxConcurrentJobs int `json:"maxConcurrentJobs,omitempty"`
	// Image overrides the runner image. Default from daemon config.
	Image string `json:"image,omitempty"`
	// Env is extra environment for every job (non-secret).
	Env map[string]string `json:"env,omitempty"`
	// Cache controls warm cache leases.
	Cache CacheSpec `json:"cache,omitempty"`
	// ForkPolicy, see constants. Default "deny".
	ForkPolicy ForkPolicy `json:"forkPolicy,omitempty"`
	// IgnoreJobs lists "workflow-file.yml:job-id" or "workflow-file.yml:*"
	// entries that are intentionally served elsewhere (e.g. deploy jobs).
	IgnoreJobs []string `json:"ignoreJobs,omitempty"`
	// Canary configures the end-to-end onboarding check.
	Canary CanarySpec `json:"canary,omitempty"`
	// Cutover configures the repo-variable toggle.
	Cutover CutoverSpec `json:"cutover,omitempty"`
	// Suspend stops accepting new jobs (running jobs finish). Like k8s suspend.
	Suspend bool `json:"suspend,omitempty"`
}

type CacheSpec struct {
	// Enabled defaults to true.
	Enabled *bool `json:"enabled,omitempty"`
	// MaxLeases is the pool size per repo. 0 = daemon default.
	MaxLeases int `json:"maxLeases,omitempty"`
	// MaxBytes caps the whole pool for this repo, e.g. "40Gi". "" = default.
	MaxBytes string `json:"maxBytes,omitempty"`
}

type CanarySpec struct {
	Mode CanaryMode `json:"mode,omitempty"`
	// Workflow file name for dispatch mode, e.g. "ci.yml".
	Workflow string `json:"workflow,omitempty"`
	Ref      string `json:"ref,omitempty"`
	// Timeout for the canary to complete. Default 30m.
	Timeout string `json:"timeout,omitempty"`
}

type CutoverSpec struct {
	// Variable is the repo Actions variable toggled by cutover/rollback.
	// Default "LANTERN_RUNNER". Value written: JSON array of Labels.
	Variable string `json:"variable,omitempty"`
}

type RepositoryStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              Phase       `json:"phase,omitempty"`
	ScaleSetID         int         `json:"scaleSetID,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	// Findings are actionable problems discovered by preflight.
	Findings       []Finding  `json:"findings,omitempty"`
	RunningJobs    int        `json:"runningJobs"`
	PendingJobs    int        `json:"pendingJobs"`
	LastJobAt      *time.Time `json:"lastJobAt,omitempty"`
	LastPreflight  *time.Time `json:"lastPreflight,omitempty"`
	TokenExpiresAt *time.Time `json:"tokenExpiresAt,omitempty"`
	CutoverActive  bool       `json:"cutoverActive,omitempty"`
}

type Phase string

const (
	PhasePending   Phase = "Pending"   // accepted, preflight not finished
	PhaseBlocked   Phase = "Blocked"   // a blocking condition is False
	PhaseReady     Phase = "Ready"     // listener running, accepting jobs
	PhaseDegraded  Phase = "Degraded"  // running but breaker open / warnings
	PhaseSuspended Phase = "Suspended" // spec.suspend
	PhaseDeleting  Phase = "Deleting"
)

type ConditionStatus string

const (
	ConditionTrue    ConditionStatus = "True"
	ConditionFalse   ConditionStatus = "False"
	ConditionUnknown ConditionStatus = "Unknown"
)

// Condition types, evaluated in this order by preflight.
const (
	CondCredentialValid       = "CredentialValid"
	CondRepoAccessible        = "RepoAccessible"
	CondPermissionsSufficient = "PermissionsSufficient"
	CondActionsPolicyOK       = "ActionsPolicyOK"
	CondWorkflowsCompatible   = "WorkflowsCompatible"
	CondRunnerRegistered      = "RunnerRegistered"
	CondCanaryPassed          = "CanaryPassed"
	CondHealthy               = "Healthy" // breaker closed, no infra failures
	CondReady                 = "Ready"   // summary
)

// Condition mirrors metav1.Condition.
type Condition struct {
	Type               string          `json:"type"`
	Status             ConditionStatus `json:"status"`
	Reason             string          `json:"reason"`  // CamelCase machine reason
	Message            string          `json:"message"` // human, actionable
	LastTransitionTime time.Time       `json:"lastTransitionTime"`
	ObservedGeneration int64           `json:"observedGeneration,omitempty"`
}

type Severity string

const (
	SeverityError   Severity = "error"   // blocks onboarding
	SeverityWarning Severity = "warning" // works, but something needs attention
	SeverityInfo    Severity = "info"
)

// Finding is one actionable preflight result.
type Finding struct {
	Severity Severity `json:"severity"`
	Check    string   `json:"check"`              // condition type it belongs to
	Code     string   `json:"code"`               // stable id, e.g. "HostedLabel"
	Location string   `json:"location,omitempty"` // "ci.yml:12 job e2e"
	Message  string   `json:"message"`
	Fix      string   `json:"fix,omitempty"` // what the user should do
}
