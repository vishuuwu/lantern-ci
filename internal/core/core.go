// Package core holds the contracts between Lantern's components. It has no
// logic and no dependencies beyond the standard library and the API types, so
// every package can import it without cycles.
//
// Ownership (one package implements each interface):
//
//	Admitter          internal/admission
//	Breaker           internal/breaker
//	HostProbe         internal/hostinfo
//	Executor          internal/executor
//	CacheStore        internal/cache
//	Quota             internal/fsquota
//	CredentialStore   internal/credentials
//	GitHub            internal/github
//	Preflighter       internal/preflight
//	Store             internal/store
//	Alerter           internal/alert
//	Control           internal/controller (consumed by internal/api)
//	ConsoleControl    internal/controller (consumed by internal/console)
package core

import (
	"context"
	"errors"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
)

// ---------- Shared value types ----------

// Profile is a resolved resource class (all sizes in bytes).
type Profile struct {
	Name          string
	MemoryReserve int64
	MemoryLimit   int64
	CPULimit      float64
	DiskQuota     int64
	PidsLimit     int64
	TmpfsSize     int64
	Timeout       time.Duration
}

// RunnerSpec is everything the executor needs to start one ephemeral runner.
type RunnerSpec struct {
	ID        string // lantern runner id, also the GitHub runner name; DNS-safe
	RepoName  string // Repository resource name (metadata.name)
	GitHub    string // owner/name
	JITConfig string // encoded JIT config; never logged
	Image     string
	Profile   Profile
	Lease     *Lease // warm cache, may be nil
	Env       map[string]string
	Labels    map[string]string // extra container labels
	// IdleTimeout overrides Executor.Options.IdleTimeout for this runner
	// alone (a runner that never reaches job-start is stopped after it).
	// 0 = use the executor's configured default. Warm-pool runners
	// (spec.warmPool) set this to their repository's warmPool.ttl.
	IdleTimeout time.Duration
}

// RunnerHandle identifies a started runner container.
type RunnerHandle struct {
	ID          string
	RepoName    string
	ContainerID string
	LeaseID     string
	StartedAt   time.Time
}

// ExitInfo is emitted once per runner when its container stops.
type ExitInfo struct {
	ID          string
	RepoName    string
	ContainerID string
	ExitCode    int
	OOMKilled   bool
	Infra       bool
	Reason      string
	FinishedAt  time.Time
	MemoryPeak  int64
	// MemoryPeakResident is the highest anon+shmem+kernel memory sampled
	// (no page cache); 0 = unknown.
	MemoryPeakResident int64
	LastPhase          string
}

// Lease is an exclusive warm-cache directory.
type Lease struct {
	ID       string
	RepoName string
	Path     string // host path; executor mounts subdirs (docker/, toolcache/, home/)
	Fresh    bool   // newly created, empty
	Bytes    int64  // size at acquire time (approx)
}

// Ticket is an admission reservation; release it exactly once.
type Ticket struct {
	ID       string
	RepoName string
	Memory   int64
	Granted  time.Time
}

// Decision explains an admission outcome.
type Decision struct {
	Admitted bool
	Reason   string // "", "memory budget", "disk 87% >= 85%", "memory pressure 31.2", ...
}

// BudgetSnapshot is exported on /v1/status and metrics. MemoryBudget is the
// live admission ceiling (see MemoryCeiling): the floor, or higher while
// elastic growth is active.
type BudgetSnapshot struct {
	MemoryBudget int64 `json:"memoryBudget"`
	// MemoryFloor is the static admission floor (the old fixed-budget
	// formula): CI is always entitled to at least this much.
	MemoryFloor int64 `json:"memoryFloor"`
	// MemoryCeiling is the current elastic ceiling; equals MemoryFloor when
	// elastic growth is off or degraded (see docs/operations.md).
	MemoryCeiling int64 `json:"memoryCeiling"`
	// MemoryCeilingMax is the configured absolute cap on MemoryCeiling.
	MemoryCeilingMax int64   `json:"memoryCeilingMax"`
	MemoryReserved   int64   `json:"memoryReserved"`
	MemoryInUse      int64   `json:"memoryInUse,omitempty"`
	Runners          int     `json:"runners"`
	MaxRunners       int     `json:"maxRunners"`
	DiskUsedPct      float64 `json:"diskUsedPct"`
	DiskFreeBytes    int64   `json:"diskFreeBytes"`
	InodesFreePct    float64 `json:"inodesFreePct"`
	PSI              PSI     `json:"psi"`
	// Device is the whole block device resolved to back DataDir ("" = could
	// not be resolved; admission falls back to host-wide PSI.IO then).
	// DeviceIOBusyPercent is that device's live I/O busy percentage, the
	// primary disk I/O admission gate (ADR-015); 0 when Device is "".
	Device              string         `json:"device,omitempty"`
	DeviceIOBusyPercent float64        `json:"deviceIOBusyPercent,omitempty"`
	LastDenial          string         `json:"lastDenial,omitempty"`
	LastDenialAt        time.Time      `json:"lastDenialAt"`
	PerRepo             map[string]int `json:"perRepo,omitempty"` // runners per repo
}

// PSI is /proc/pressure avg10 "some" percentages.
type PSI struct {
	CPU    float64 `json:"cpu"`
	Memory float64 `json:"memory"`
	IO     float64 `json:"io"`
}

// HostFacts are discovered once at startup (and refreshed).
type HostFacts struct {
	NumCPU          int      `json:"numCPU"`
	MemTotal        int64    `json:"memTotal"`
	OtherMemoryMin  int64    `json:"otherMemoryMin"` // sum of MemoryMin of non-lantern slices
	CgroupV2        bool     `json:"cgroupV2"`
	SystemdCgroup   bool     `json:"systemdCgroup"` // docker uses systemd cgroup driver
	DockerRuntimes  []string `json:"dockerRuntimes"`
	DataDirFS       string   `json:"dataDirFS"` // filesystem type
	XFSProjectQuota bool     `json:"xfsProjectQuota"`
	KernelVersion   string   `json:"kernelVersion"`
	DataDirBytes    int64    `json:"dataDirBytes"` // total size of the filesystem holding DataDir (0 = unknown)
}

// ---------- Interfaces ----------

var ErrNoCapacity = errors.New("no capacity")

// Admitter decides whether a runner may start now.
type Admitter interface {
	TryAcquire(repoName string, p Profile, repoCap int) (Ticket, Decision)
	Release(t Ticket)
	Snapshot() BudgetSnapshot
	// Changed fires (non-blocking, coalesced) whenever capacity may have freed.
	Changed() <-chan struct{}
}

// HostProbe reads live host signals.
type HostProbe interface {
	Facts(ctx context.Context) (HostFacts, error)
	PSI() (PSI, error)
	Disk(path string) (usedPct float64, freeBytes int64, inodesFreePct float64, err error)
}

// Breaker is a per-repo circuit breaker for infrastructure failures.
type Breaker interface {
	// Allow reports whether new runners may be started for repo.
	Allow(repoName string) (ok bool, retryAt time.Time)
	RecordSuccess(repoName string)
	// RecordFailure returns true if this failure opened the breaker.
	RecordFailure(repoName, reason string) (opened bool)
	State(repoName string) BreakerState
}

type BreakerState struct {
	Open        bool      `json:"open"`
	Failures    int       `json:"failures"`
	LastReason  string    `json:"lastReason,omitempty"`
	RetryAt     time.Time `json:"retryAt"`
	OpenedCount int       `json:"openedCount"`
}

// Executor manages runner containers.
type Executor interface {
	// Preflight verifies docker, runtime, image, slice and network exist.
	Preflight(ctx context.Context) error
	Start(ctx context.Context, spec RunnerSpec) (RunnerHandle, error)
	// Stop gracefully stops (then kills) a runner. Idempotent.
	Stop(ctx context.Context, id string, grace time.Duration) error
	// Remove deletes container, anonymous volumes and the job dir. Idempotent.
	Remove(ctx context.Context, id string) error
	// List returns all lantern-managed runner containers (for adoption on boot).
	List(ctx context.Context) ([]RunnerHandle, error)
	// Exits streams ExitInfo for every managed runner that stops. The channel
	// is closed when ctx passed to Run is done.
	Exits() <-chan ExitInfo
	// Run watches docker events until ctx is done.
	Run(ctx context.Context) error
}

// CacheStore hands out exclusive warm-cache leases.
type CacheStore interface {
	Acquire(ctx context.Context, repoName string) (*Lease, error) // nil, nil if disabled/at cap
	Release(ctx context.Context, l *Lease, healthy bool) error    // unhealthy leases are deleted
	Purge(ctx context.Context, repoName string) error
	GC(ctx context.Context, targetFreeBytes int64) (freed int64, err error)
	Usage() map[string]int64 // bytes per repo
}

// Quota enforces per-directory disk limits.
type Quota interface {
	Supported() bool
	Set(path string, bytes int64) error
	Clear(path string) error
	Usage(path string) (int64, error)
}

// Credential is a secret for one GitHub identity.
type Credential struct {
	Ref            string `json:"ref"`
	Type           string `json:"type"` // "pat" | "app"
	Token          string `json:"token,omitempty"`
	AppClientID    string `json:"appClientID,omitempty"`
	InstallationID int64  `json:"installationID,omitempty"`
	PrivateKeyPEM  string `json:"privateKeyPEM,omitempty"`
}

type CredentialStore interface {
	Get(ref string) (Credential, error)
	Set(c Credential) error
	Delete(ref string) error
	List() ([]string, error)
}

// GitHub is the REST surface Lantern needs beyond the scaleset client.
type GitHub interface {
	// Probe performs GET /repos/{o}/{r} and returns metadata + token facts.
	Probe(ctx context.Context) (RepoInfo, TokenInfo, error)
	// CheckPermission performs a harmless request requiring perm and reports
	// whether it is granted (missing -> false with the accepted-permissions header).
	CheckPermission(ctx context.Context, perm string) (bool, string, error)
	ActionsPermissions(ctx context.Context) (ActionsPolicy, error)
	ListWorkflowFiles(ctx context.Context, ref string) (map[string][]byte, error)
	ListVariables(ctx context.Context) (map[string]string, error)
	SetVariable(ctx context.Context, name, value string) error
	DeleteVariable(ctx context.Context, name string) error
	DispatchWorkflow(ctx context.Context, workflow, ref string) (runID int64, err error)
	ListRunners(ctx context.Context) ([]GitHubRunner, error)
	DeleteRunner(ctx context.Context, id int64) error
	// GetWorkflowRun fetches GET /repos/{o}/{r}/actions/runs/{runID}: the
	// commit, branch, PR and status context a scaleset job message does not
	// carry. Callers should cache the result; it is one call per run id, not
	// per job.
	GetWorkflowRun(ctx context.Context, runID int64) (WorkflowRun, error)
}

// WorkflowRun is the human context of a GitHub Actions run, resolved from
// GET /repos/{o}/{r}/actions/runs/{runID}. The console's run grouping (PR/
// branch/scheduled → commit → run → job) is built from this plus the
// RunnerRecords that reference the same WorkflowRunID.
type WorkflowRun struct {
	RunID         int64     `json:"runID"`
	HeadSHA       string    `json:"headSHA"`
	HeadBranch    string    `json:"headBranch"`
	PRNumber      int       `json:"prNumber,omitempty"`
	PRTitle       string    `json:"prTitle,omitempty"`
	PRURL         string    `json:"prURL,omitempty"`
	CommitMessage string    `json:"commitMessage"` // first line only
	Event         string    `json:"event"`         // "push" | "pull_request" | "schedule" | "workflow_dispatch" | ...
	DisplayTitle  string    `json:"displayTitle"`
	HTMLURL       string    `json:"htmlURL"`
	Status        string    `json:"status"`               // queued | in_progress | completed
	Conclusion    string    `json:"conclusion,omitempty"` // success | failure | cancelled | skipped | ... ("" until completed)
	FetchedAt     time.Time `json:"fetchedAt"`
}

// Terminal reports whether this run has reached a final status, so a cache
// entry never needs to be refreshed again.
func (w WorkflowRun) Terminal() bool { return w.Status == "completed" }

type RepoInfo struct {
	FullName      string `json:"fullName"`
	Private       bool   `json:"private"`
	Visibility    string `json:"visibility"`
	DefaultBranch string `json:"defaultBranch"`
	Archived      bool   `json:"archived"`
	Fork          bool   `json:"fork"`
	Owner         string `json:"owner"`
	OwnerIsOrg    bool   `json:"ownerIsOrg"`
}

type TokenInfo struct {
	Kind       string     `json:"kind"` // "classic-pat" | "fine-grained-pat" | "app"
	Scopes     []string   `json:"scopes,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	RateRemain int        `json:"rateRemain"`
}

type ActionsPolicy struct {
	Enabled              bool
	AllowedActions       string // all | local_only | selected
	ForkApproval         string // first_time_contributors_new_to_github | first_time_contributors | all_external_contributors | ""
	SHAPinningRequired   bool
	DefaultWorkflowPerms string
	CanApprovePRReviews  bool
	Unknown              []string // fields we could not read (permission missing)
}

type GitHubRunner struct {
	ID     int64
	Name   string
	Status string
	Busy   bool
	Labels []string
}

// Preflighter evaluates onboarding conditions for one repository.
type Preflighter interface {
	Run(ctx context.Context, repo v1alpha1.Repository, cred Credential) PreflightResult
}

type PreflightResult struct {
	Conditions []v1alpha1.Condition
	Findings   []v1alpha1.Finding
	Token      TokenInfo
	Repo       RepoInfo
	// Jobs lists every workflow job and where it runs. nil means the
	// workflows could not be read (keep the last known list); an empty,
	// non-nil slice means there are no jobs.
	Jobs []JobInfo
	// Labels are the labels the workflows were checked against. When the
	// repository has no spec.labels (onboarding preview), preflight infers
	// them from the workflows; nil when the workflows were not read.
	Labels []string
}

// JobInfo describes one workflow job as preflight sees it. Class is one of
// v1alpha1.JobClass*. v1alpha1.JobInfo has the same JSON.
type JobInfo struct {
	Key      string   `json:"key"`      // "ci.yml:tests"
	Workflow string   `json:"workflow"` // "ci.yml"
	JobID    string   `json:"jobID"`
	Name     string   `json:"name"`     // display name ("" = JobID)
	RunsOn   []string `json:"runsOn"`   // resolved labels, or the raw expression
	Class    string   `json:"class"`    // lantern | hosted | elsewhere | unserved | unresolved | ignored
	Deploy   bool     `json:"deploy"`   // looks like a deploy job (name/file contains deploy or release, or uses environment:)
	Triggers []string `json:"triggers"` // on: events of the workflow
	Message  string   `json:"message"`  // one line for humans
	Fix      string   `json:"fix,omitempty"`
	Snippet  string   `json:"snippet,omitempty"` // hosted only: the one-line runs-on change
}

// Store persists desired state, status, runners and events.
type Store interface {
	UpsertRepository(ctx context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error) // bumps generation on spec change
	GetRepository(ctx context.Context, name string) (v1alpha1.Repository, error)              // ErrNotFound
	ListRepositories(ctx context.Context) ([]v1alpha1.Repository, error)
	DeleteRepository(ctx context.Context, name string) error
	UpdateStatus(ctx context.Context, name string, st v1alpha1.RepositoryStatus) error

	PutRunner(ctx context.Context, r RunnerRecord) error
	ListRunners(ctx context.Context, activeOnly bool) ([]RunnerRecord, error)
	FinishRunner(ctx context.Context, id string, exit ExitInfo) error

	AppendEvent(ctx context.Context, e Event) error
	ListEvents(ctx context.Context, repoName string, limit int) ([]Event, error)
	Close() error
}

var ErrNotFound = errors.New("not found")

// ErrConflict marks a request that clashes with current state (e.g. deleting
// a credential still referenced, cutover while blocked). The API maps it to 409.
var ErrConflict = errors.New("conflict")

// ErrInvalid marks a request that is malformed or fails validation. The API
// maps it (and *v1alpha1.ValidationError) to 400.
var ErrInvalid = errors.New("invalid")

type RunnerRecord struct {
	ID                 string     `json:"id"`
	RepoName           string     `json:"repoName"`
	ContainerID        string     `json:"containerID,omitempty"`
	LeaseID            string     `json:"leaseID,omitempty"`
	TicketMem          int64      `json:"ticketMem"`
	State              string     `json:"state"` // starting|idle|busy|done|failed
	JobID              string     `json:"jobID,omitempty"`
	JobName            string     `json:"jobName,omitempty"`
	WorkflowRef        string     `json:"workflowRef,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
	StartedAt          *time.Time `json:"startedAt,omitempty"`
	FinishedAt         *time.Time `json:"finishedAt,omitempty"`
	ExitCode           *int       `json:"exitCode,omitempty"`
	Infra              bool       `json:"infra"`
	Reason             string     `json:"reason,omitempty"`
	JobResult          string     `json:"jobResult,omitempty"`
	WorkflowRunID      int64      `json:"workflowRunID,omitempty"`
	MemoryPeak         int64      `json:"memoryPeak,omitempty"`
	MemoryPeakResident int64      `json:"memoryPeakResident,omitempty"`
	OOMKilled          bool       `json:"oomKilled,omitempty"`
}

type EventType string

const (
	EventNormal  EventType = "Normal"
	EventWarning EventType = "Warning"
)

// Event is a k8s-style event attached to a repository ("" = system).
type Event struct {
	Time     time.Time `json:"time"`
	RepoName string    `json:"repo,omitempty"`
	Type     EventType `json:"type"`
	Reason   string    `json:"reason"`
	Message  string    `json:"message"`
}

// Alerter sends operator notifications (deduplicated by key).
type Alerter interface {
	Alert(ctx context.Context, a Alert)
}

type Alert struct {
	Key      string // dedup key
	Severity string // info|warning|critical
	RepoName string
	Title    string
	Text     string
}

// Control is the daemon's control plane used by the API server.
type Control interface {
	Apply(ctx context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error)
	Delete(ctx context.Context, name string) error
	Get(ctx context.Context, name string) (v1alpha1.Repository, error)
	List(ctx context.Context) ([]v1alpha1.Repository, error)
	Preflight(ctx context.Context, name string) (v1alpha1.Repository, error) // re-run now, synchronous
	Cutover(ctx context.Context, name string) error
	Rollback(ctx context.Context, name string) error
	PurgeCache(ctx context.Context, name string) error
	SetCredential(ctx context.Context, c Credential) error
	DeleteCredential(ctx context.Context, ref string) error
	ListCredentials(ctx context.Context) ([]string, error)
	Runners(ctx context.Context, repoName string) ([]RunnerRecord, error)
	Events(ctx context.Context, repoName string, limit int) ([]Event, error)
	Status(ctx context.Context) (SystemStatus, error)
}

type SystemStatus struct {
	Version   string                  `json:"version"`
	StartedAt time.Time               `json:"startedAt"`
	Host      HostFacts               `json:"host"`
	Budget    BudgetSnapshot          `json:"budget"`
	Breakers  map[string]BreakerState `json:"breakers"`
	Cache     map[string]int64        `json:"cache"`
	Runtime   string                  `json:"runtime"` // resolved runner runtime
	Warnings  []string                `json:"warnings,omitempty"`
	// ConsoleURL is where the web console listens ("" = disabled).
	ConsoleURL string `json:"consoleURL,omitempty"`
}

// ConsoleControl is the control plane used by the web console
// (internal/console). It extends Control with the onboarding and per-repo
// actions the console offers; internal/controller implements it.
type ConsoleControl interface {
	Control
	// Preview runs preflight for a repository that is not stored, with an
	// in-memory credential when req.Token is set. Nothing is persisted.
	Preview(ctx context.Context, req PreviewRequest) (PreviewResult, error)
	// SetRepoToken replaces the PAT of repository name and re-runs preflight.
	SetRepoToken(ctx context.Context, name, token string) (v1alpha1.Repository, error)
	// Suspend and Resume set spec.suspend.
	Suspend(ctx context.Context, name string) (v1alpha1.Repository, error)
	Resume(ctx context.Context, name string) (v1alpha1.Repository, error)
	// RepoRunners returns up to limit runner records of one repository,
	// newest first, finished ones included (limit <= 0: all).
	RepoRunners(ctx context.Context, name string, limit int) ([]RunnerRecord, error)
	// PatchJobs replaces spec.jobs.
	PatchJobs(ctx context.Context, name string, jobs v1alpha1.JobsSpec) (v1alpha1.Repository, error)
	// WorkflowRuns resolves whatever metadata is already cached for runIDs
	// (deduplicated, 0 ignored) and returns it keyed by run id; a run not in
	// the result has not been fetched yet (never blocks on GitHub) but a
	// fetch for it is enqueued in the background, bounded, and the next call
	// after it lands will include it.
	WorkflowRuns(ctx context.Context, name string, runIDs []int64) (map[int64]WorkflowRun, error)
}

// PreviewRequest is a dry-run onboarding request.
type PreviewRequest struct {
	// URL is "https://github.com/o/r", "github.com/o/r" or "o/r".
	URL string `json:"url"`
	// Token is a PAT used in memory only. Either Token or CredentialRef.
	Token         string `json:"token,omitempty"`
	CredentialRef string `json:"credentialRef,omitempty"`
	// Labels to check against; empty means infer them from the workflows.
	Labels []string `json:"labels,omitempty"`
}

// PreviewResult is what onboarding would find.
type PreviewResult struct {
	GitHub          string               `json:"github"`
	GitHubURL       string               `json:"githubURL"`
	SuggestedName   string               `json:"suggestedName"`
	SuggestedLabels []string             `json:"suggestedLabels"`
	Repo            RepoInfo             `json:"repo"`
	Token           TokenInfo            `json:"token"`
	Conditions      []v1alpha1.Condition `json:"conditions"`
	Findings        []v1alpha1.Finding   `json:"findings"`
	Jobs            []JobInfo            `json:"jobs"`
}
