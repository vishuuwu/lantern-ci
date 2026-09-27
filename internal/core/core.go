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
	// Infra is true when the runner failed for reasons outside the job
	// (never registered, ENOSPC, image missing). Stops Lantern initiates
	// (timeout, idle-timeout, Stop) are not Infra; see ExitInfo.Reason.
	// A job whose steps failed exits the runner with code 0 and is NOT Infra.
	Infra      bool
	Reason     string
	FinishedAt time.Time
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

// BudgetSnapshot is exported on /v1/status and metrics.
type BudgetSnapshot struct {
	MemoryBudget   int64          `json:"memoryBudget"`
	MemoryReserved int64          `json:"memoryReserved"`
	Runners        int            `json:"runners"`
	MaxRunners     int            `json:"maxRunners"`
	DiskUsedPct    float64        `json:"diskUsedPct"`
	DiskFreeBytes  int64          `json:"diskFreeBytes"`
	InodesFreePct  float64        `json:"inodesFreePct"`
	PSI            PSI            `json:"psi"`
	LastDenial     string         `json:"lastDenial,omitempty"`
	LastDenialAt   time.Time      `json:"lastDenialAt"`
	PerRepo        map[string]int `json:"perRepo,omitempty"` // runners per repo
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
}

type RepoInfo struct {
	FullName      string
	Private       bool
	Visibility    string
	DefaultBranch string
	Archived      bool
	Fork          bool
	Owner         string
	OwnerIsOrg    bool
}

type TokenInfo struct {
	Kind       string // "classic-pat" | "fine-grained-pat" | "app"
	Scopes     []string
	ExpiresAt  *time.Time
	RateRemain int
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
	ID          string     `json:"id"`
	RepoName    string     `json:"repoName"`
	ContainerID string     `json:"containerID,omitempty"`
	LeaseID     string     `json:"leaseID,omitempty"`
	TicketMem   int64      `json:"ticketMem"`
	State       string     `json:"state"` // starting|idle|busy|done|failed
	JobID       string     `json:"jobID,omitempty"`
	JobName     string     `json:"jobName,omitempty"`
	WorkflowRef string     `json:"workflowRef,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	ExitCode    *int       `json:"exitCode,omitempty"`
	Infra       bool       `json:"infra"`
	Reason      string     `json:"reason,omitempty"`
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
}
