package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

var update = flag.Bool("update", false, "rewrite golden files in testdata/")

var testNow = time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) *time.Time {
	t := testNow.Add(-d)
	return &t
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *update {
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "run `go test ./cmd/lanternctl -update` to create golden files")
	require.Equal(t, string(want), string(got))
}

// fixtureRepo is a repository mid-onboarding: blocked on one workflow
// problem, with warnings and running jobs.
func fixtureRepo() v1alpha1.Repository {
	r := v1alpha1.Repository{
		Metadata: v1alpha1.ObjectMeta{
			Name: "notetaker", Generation: 3, CreationTimestamp: ago(7*24*time.Hour + 3*time.Hour),
			Labels: map[string]string{"team": "ml"},
		},
		Spec: v1alpha1.RepositorySpec{
			GitHub:            "acme/notetaker",
			CredentialRef:     "notetaker-pat",
			Labels:            []string{"self-hosted", "notetaker-ci"},
			MaxConcurrentJobs: 8,
			IgnoreJobs:        []string{"deploy.yml:*"},
			Cache:             v1alpha1.CacheSpec{MaxBytes: "40Gi"},
		},
		Status: v1alpha1.RepositoryStatus{
			ObservedGeneration: 3,
			Phase:              v1alpha1.PhaseBlocked,
			ScaleSetID:         17,
			RunningJobs:        2,
			PendingJobs:        1,
			LastJobAt:          ago(4 * time.Minute),
			LastPreflight:      ago(90 * time.Second),
			TokenExpiresAt:     ago(-5 * 24 * time.Hour),
			Conditions: []v1alpha1.Condition{
				{Type: v1alpha1.CondReady, Status: v1alpha1.ConditionFalse, Reason: "Blocked", Message: "WorkflowsCompatible is False.", LastTransitionTime: *ago(90 * time.Second)},
				{Type: v1alpha1.CondCredentialValid, Status: v1alpha1.ConditionTrue, Reason: "TokenValid", Message: "Fine-grained token, expires in 5 days.", LastTransitionTime: *ago(7 * 24 * time.Hour)},
				{Type: v1alpha1.CondRepoAccessible, Status: v1alpha1.ConditionTrue, Reason: "Accessible", Message: "Private repository, default branch main.", LastTransitionTime: *ago(7 * 24 * time.Hour)},
				{Type: v1alpha1.CondWorkflowsCompatible, Status: v1alpha1.ConditionFalse, Reason: "UnservedLabels", Message: "1 job would queue forever.", LastTransitionTime: *ago(90 * time.Second)},
			},
			Findings: []v1alpha1.Finding{
				{Severity: v1alpha1.SeverityWarning, Check: v1alpha1.CondCredentialValid, Code: "TokenExpiresSoon", Message: "The token expires 2026-10-02.", Fix: "Rotate it and run `lanternctl creds set notetaker-pat --pat-stdin`."},
				{Severity: v1alpha1.SeverityError, Check: v1alpha1.CondWorkflowsCompatible, Code: "UnservedLabel", Location: "ci.yml:40 job e2e-gpu", Message: "runs-on [self-hosted, gpu] matches no runner; the job will queue for 24h.", Fix: "Add gpu to spec.labels, or add \"ci.yml:e2e-gpu\" to spec.ignoreJobs."},
				{Severity: v1alpha1.SeverityInfo, Check: v1alpha1.CondWorkflowsCompatible, Code: "HostedLabel", Location: "lint.yml:8 job lint", Message: "runs-on ubuntu-latest stays on GitHub."},
			},
		},
	}
	v1alpha1.Default(&r, v1alpha1.Defaults{})
	return r
}

func fixtureRunners() []core.RunnerRecord {
	exit, zero := 66, 0
	return []core.RunnerRecord{
		{ID: "lnt-notetaker-0a1b2c3d", RepoName: "notetaker", State: "busy", JobName: "test", WorkflowRef: "ci.yml", ContainerID: "4f1d2e3c4b5a69788796a5b4", LeaseID: "l-01", TicketMem: 2 << 30, CreatedAt: *ago(3 * time.Minute)},
		{ID: "lnt-notetaker-9f8e7d6c", RepoName: "notetaker", State: "failed", CreatedAt: *ago(40 * time.Minute), ExitCode: &exit, Infra: true, Reason: "runner failed to register", TicketMem: 1 << 30},
		{ID: "lnt-notetaker-5e6f7a8b", RepoName: "notetaker", State: "done", JobName: "lint", WorkflowRef: "ci.yml", CreatedAt: *ago(55 * time.Minute), ExitCode: &zero, JobResult: "failed", TicketMem: 1 << 30},
	}
}

func fixtureEvents() []core.Event {
	return []core.Event{
		{Time: *ago(7 * 24 * time.Hour), RepoName: "notetaker", Type: core.EventNormal, Reason: "Applied", Message: "Repository created."},
		{Time: *ago(40 * time.Minute), RepoName: "notetaker", Type: core.EventWarning, Reason: "InfraFailure", Message: "Runner lnt-notetaker-9f8e7d6c exited 66: runner failed to register."},
		{Time: *ago(90 * time.Second), RepoName: "notetaker", Type: core.EventWarning, Reason: "PreflightFailed", Message: "WorkflowsCompatible: 1 job would queue forever."},
	}
}

func TestRenderGet(t *testing.T) {
	ready := fixtureRepo()
	ready.Metadata.Name, ready.Spec.GitHub = "web", "acme/web"
	ready.Metadata.CreationTimestamp = ago(5 * time.Minute)
	ready.Status = v1alpha1.RepositoryStatus{Phase: v1alpha1.PhaseReady, RunningJobs: 5, CutoverActive: true,
		Conditions: []v1alpha1.Condition{{Type: v1alpha1.CondReady, Status: v1alpha1.ConditionTrue}}}
	fresh := v1alpha1.Repository{Metadata: v1alpha1.ObjectMeta{Name: "fresh"}, Spec: v1alpha1.RepositorySpec{GitHub: "acme/fresh"}}
	repos := []v1alpha1.Repository{fresh, fixtureRepo(), ready}

	var buf bytes.Buffer
	renderRepoTable(&buf, repos, testNow, false)
	golden(t, "get", buf.Bytes())

	buf.Reset()
	renderRepoTable(&buf, repos, testNow, true)
	golden(t, "get-wide", buf.Bytes())
}

func TestRenderDescribe(t *testing.T) {
	var buf bytes.Buffer
	renderDescribe(&buf, fixtureRepo(), fixtureRunners(), fixtureEvents(), testNow)
	golden(t, "describe", buf.Bytes())

	minimal := v1alpha1.Repository{
		APIVersion: v1alpha1.APIVersion, Kind: v1alpha1.KindRepo,
		Metadata: v1alpha1.ObjectMeta{Name: "fresh", Generation: 1, CreationTimestamp: ago(10 * time.Second)},
		Spec:     v1alpha1.RepositorySpec{GitHub: "acme/fresh", CredentialRef: "pat"},
	}
	buf.Reset()
	renderDescribe(&buf, minimal, nil, nil, testNow)
	golden(t, "describe-minimal", buf.Bytes())

	warm := fixtureRepo()
	warm.Metadata.Name, warm.Spec.GitHub = "warmed", "acme/warmed"
	warm.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 2, TTL: "10m"}
	warm.Status.WarmPoolSize = 2
	warm.Status.WarmPoolHits = 7
	buf.Reset()
	renderDescribe(&buf, warm, nil, nil, testNow)
	golden(t, "describe-warmpool", buf.Bytes())
}

func TestRenderPreflightRunnersEvents(t *testing.T) {
	var buf bytes.Buffer
	renderPreflight(&buf, fixtureRepo(), testNow)
	golden(t, "preflight", buf.Bytes())

	buf.Reset()
	renderRunners(&buf, fixtureRunners(), testNow, true)
	golden(t, "runners-wide", buf.Bytes())

	events := append(fixtureEvents(), core.Event{Time: *ago(time.Second), Type: core.EventNormal, Reason: "Started", Message: "lanternd started."})
	buf.Reset()
	renderEvents(&buf, events, testNow, true)
	golden(t, "events", buf.Bytes())
}

func TestRenderStatus(t *testing.T) {
	st := core.SystemStatus{
		Version:   "v0.1.0",
		StartedAt: *ago(26 * time.Hour),
		Runtime:   "sysbox",
		Host: core.HostFacts{
			NumCPU: 16, MemTotal: 30 << 30, OtherMemoryMin: 23 << 29, CgroupV2: true, SystemdCgroup: true,
			DockerRuntimes: []string{"runc", "sysbox-runc"}, DataDirFS: "xfs", XFSProjectQuota: true, KernelVersion: "6.8.0",
		},
		Budget: core.BudgetSnapshot{
			MemoryBudget: 13 << 30, MemoryFloor: 10 << 30, MemoryCeiling: 13 << 30, MemoryCeilingMax: 20 << 30,
			MemoryReserved: 4 << 30, Runners: 3, MaxRunners: 64,
			DiskUsedPct: 55, DiskFreeBytes: 80 << 30, InodesFreePct: 97,
			PSI:                 core.PSI{CPU: 12.5, Memory: 0.4, IO: 3},
			Device:              "nvme0n1",
			DeviceIOBusyPercent: 27.5,
			LastDenial:          "memory budget", LastDenialAt: *ago(2 * time.Minute),
			PerRepo: map[string]int{"web": 1, "notetaker": 2},
		},
		Breakers: map[string]core.BreakerState{
			"notetaker": {Open: true, Failures: 3, LastReason: "dockerd did not start within 60s", RetryAt: testNow.Add(4 * time.Minute), OpenedCount: 1},
			"web":       {},
		},
		Cache:    map[string]int64{"notetaker": 12 << 30, "web": 900 << 20},
		Warnings: []string{"docker uses the cgroupfs driver; runners cannot join lantern.slice"},
	}
	var buf bytes.Buffer
	renderStatus(&buf, st, testNow)
	golden(t, "status", buf.Bytes())
}

func TestHumanDuration(t *testing.T) {
	tests := map[time.Duration]string{
		-time.Second:                  "0s",
		45 * time.Second:              "45s",
		5*time.Minute + 3*time.Second: "5m3s",
		90 * time.Minute:              "90m",
		5*time.Hour + 30*time.Minute:  "5h30m",
		30 * time.Hour:                "30h",
		(3*24 + 4) * time.Hour:        "3d4h",
		3 * 24 * time.Hour:            "3d",
		40 * 24 * time.Hour:           "40d",
		3 * 365 * 24 * time.Hour:      "3y",
	}
	for d, want := range tests {
		require.Equal(t, want, humanDuration(d), d.String())
	}
}

func TestFormatBytesAndBar(t *testing.T) {
	require.Equal(t, "512B", formatBytes(512))
	require.Equal(t, "1.5Ki", formatBytes(1536))
	require.Equal(t, "10.0Gi", formatBytes(10<<30))
	require.Equal(t, "[##........]", bar(0.2, 10))
	require.Equal(t, "[##########]", bar(1.7, 10))
}
