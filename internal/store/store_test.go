package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

func newStore(t *testing.T, opts Options) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := New(context.Background(), path, opts, nil)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	return s, path
}

func repo(name string) v1alpha1.Repository {
	r := v1alpha1.Repository{
		Metadata: v1alpha1.ObjectMeta{Name: name},
		Spec:     v1alpha1.RepositorySpec{GitHub: "example/" + name, CredentialRef: "cred"},
	}
	v1alpha1.Default(&r, v1alpha1.Defaults{})
	return r
}

func TestMigrateFromEmptyAndReopen(t *testing.T) {
	ctx := context.Background()
	s, path := newStore(t, Options{})
	v, err := s.SchemaVersion(ctx)
	require.NoError(t, err)
	migrations, err := loadMigrations()
	require.NoError(t, err)
	require.Equal(t, len(migrations), v)

	_, err = s.UpsertRepository(ctx, repo("a"))
	require.NoError(t, err)
	require.NoError(t, s.Close())

	// Reopening is a no-op migration and keeps data.
	s2, err := New(ctx, path, Options{}, nil)
	require.NoError(t, err)
	defer s2.Close()
	_, err = s2.GetRepository(ctx, "a")
	require.NoError(t, err)

	var mode string
	require.NoError(t, s2.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode))
	require.Equal(t, "wal", mode)
	var fk int
	require.NoError(t, s2.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk))
	require.Equal(t, 1, fk)
}

// TestUpgradeFromV1 opens a database written by a schema-v1 Lantern: the
// job_result migration must apply and keep existing runner rows readable.
func TestUpgradeFromV1(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	v1, err := migrationFS.ReadFile("migrations/0001_init.sql")
	require.NoError(t, err)
	for _, stmt := range []string{
		`CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied INTEGER NOT NULL)`,
		string(v1),
		`INSERT INTO schema_version (version, applied) VALUES (1, 0)`,
		`INSERT INTO repositories (name, spec, generation, created, updated) VALUES ('app', '{}', 1, 0, 0)`,
		`INSERT INTO runners (id, repo, state, created) VALUES ('old', 'app', 'busy', 1)`,
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := New(ctx, path, Options{}, nil)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.SchemaVersion(ctx)
	require.NoError(t, err)
	migrations, err := loadMigrations()
	require.NoError(t, err)
	require.Equal(t, len(migrations), v)

	runners, err := s.ListRunners(ctx, false)
	require.NoError(t, err)
	require.Len(t, runners, 1)
	require.Equal(t, "old", runners[0].ID)
	require.Empty(t, runners[0].JobResult)
	require.Zero(t, runners[0].MemoryPeak, "rows from before 0003 read as unknown peak")
	require.Zero(t, runners[0].MemoryPeakResident, "rows from before 0004 read as unknown resident peak")
	require.Zero(t, runners[0].WorkflowRunID, "rows from before 0005 read as having no run id")

	require.NoError(t, s.SetRunnerJobResult(ctx, "old", "failed"))
	runners, err = s.ListRunners(ctx, false)
	require.NoError(t, err)
	require.Equal(t, "failed", runners[0].JobResult)
}

func TestMemoryPeakPersisted(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, Options{})
	_, err := s.UpsertRepository(ctx, repo("app"))
	require.NoError(t, err)
	for _, id := range []string{"oom", "ok"} {
		require.NoError(t, s.PutRunner(ctx, core.RunnerRecord{ID: id, RepoName: "app", State: "busy"}))
	}
	require.NoError(t, s.FinishRunner(ctx, "oom", core.ExitInfo{ExitCode: 137, OOMKilled: true, MemoryPeak: 4 << 30, MemoryPeakResident: 3 << 30}))
	require.NoError(t, s.FinishRunner(ctx, "ok", core.ExitInfo{ExitCode: 0, MemoryPeak: 1 << 30, MemoryPeakResident: 1 << 29}))
	require.NoError(t, s.PutRunner(ctx, core.RunnerRecord{ID: "oom", RepoName: "app", State: StateFailed}))

	all, err := s.ListRunners(ctx, false)
	require.NoError(t, err)
	byID := map[string]core.RunnerRecord{}
	for _, r := range all {
		byID[r.ID] = r
	}
	require.Equal(t, int64(4<<30), byID["oom"].MemoryPeak)
	require.Equal(t, int64(3<<30), byID["oom"].MemoryPeakResident, "PutRunner never lowers it")
	require.True(t, byID["oom"].OOMKilled)
	require.Equal(t, int64(1<<29), byID["ok"].MemoryPeakResident)
	require.Equal(t, int64(1<<30), byID["ok"].MemoryPeak)
	require.False(t, byID["ok"].OOMKilled)
}

func TestRunnerWorkflowRunID(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, Options{})
	_, err := s.UpsertRepository(ctx, repo("app"))
	require.NoError(t, err)

	require.NoError(t, s.PutRunner(ctx, core.RunnerRecord{ID: "r0", RepoName: "app", State: "busy", WorkflowRunID: 123}))
	all, err := s.ListRunners(ctx, true)
	require.NoError(t, err)
	require.EqualValues(t, 123, all[0].WorkflowRunID)

	// A later PutRunner with WorkflowRunID 0 (e.g. a stale snapshot) never
	// un-links a runner from the run it was already tied to.
	require.NoError(t, s.PutRunner(ctx, core.RunnerRecord{ID: "r0", RepoName: "app", State: "busy"}))
	all, err = s.ListRunners(ctx, true)
	require.NoError(t, err)
	require.EqualValues(t, 123, all[0].WorkflowRunID)
}

func TestWorkflowRunCache(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, Options{Now: func() time.Time { return time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC) }})
	_, err := s.UpsertRepository(ctx, repo("app"))
	require.NoError(t, err)

	_, ok, err := s.GetWorkflowRun(ctx, "app", 1)
	require.NoError(t, err)
	require.False(t, ok, "never fetched")

	run := core.WorkflowRun{
		RunID: 1, HeadSHA: "abc123", HeadBranch: "main", CommitMessage: "Bump version",
		Event: "push", DisplayTitle: "Bump version", HTMLURL: "https://github.com/acme/app/actions/runs/1",
		Status: "in_progress",
	}
	require.NoError(t, s.PutWorkflowRun(ctx, "app", run))
	got, ok, err := s.GetWorkflowRun(ctx, "app", 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "abc123", got.HeadSHA)
	require.Equal(t, "in_progress", got.Status)
	require.False(t, got.FetchedAt.IsZero())

	// A refetch (the run completed) replaces the row in place.
	run.Status, run.Conclusion = "completed", "success"
	require.NoError(t, s.PutWorkflowRun(ctx, "app", run))
	got, ok, err = s.GetWorkflowRun(ctx, "app", 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "completed", got.Status)
	require.Equal(t, "success", got.Conclusion)
	require.True(t, got.Terminal())

	require.NoError(t, s.PutWorkflowRun(ctx, "app", core.WorkflowRun{
		RunID: 2, HeadSHA: "def456", HeadBranch: "feature", PRNumber: 7, PRTitle: "Add feature", Status: "completed", Conclusion: "failure",
	}))
	require.ErrorIs(t, s.PutWorkflowRun(ctx, "nope", core.WorkflowRun{RunID: 3}), core.ErrNotFound)
	require.Error(t, s.PutWorkflowRun(ctx, "app", core.WorkflowRun{}), "run id 0 is rejected")

	byID, err := s.ListWorkflowRuns(ctx, "app", []int64{1, 2, 3, 0, 1})
	require.NoError(t, err)
	require.Len(t, byID, 2, "run 3 was never fetched and 0 is ignored")
	require.Equal(t, 7, byID[2].PRNumber)
	require.Equal(t, "Add feature", byID[2].PRTitle)

	empty, err := s.ListWorkflowRuns(ctx, "app", nil)
	require.NoError(t, err)
	require.Empty(t, empty)

	// Deleting the repository drops its cached runs too (CASCADE).
	require.NoError(t, s.DeleteRepository(ctx, "app"))
	_, err = s.UpsertRepository(ctx, repo("app"))
	require.NoError(t, err)
	byID, err = s.ListWorkflowRuns(ctx, "app", []int64{1, 2})
	require.NoError(t, err)
	require.Empty(t, byID)
}

func TestRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	s, path := newStore(t, Options{})
	_, err := s.db.ExecContext(ctx, `INSERT INTO schema_version (version, applied) VALUES (999, 0)`)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = New(ctx, path, Options{}, nil)
	require.ErrorContains(t, err, "newer than this binary")
}

func TestUpsertGenerationAndStatus(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, Options{})

	r := repo("app")
	got, err := s.UpsertRepository(ctx, r)
	require.NoError(t, err)
	require.EqualValues(t, 1, got.Metadata.Generation)
	require.NotNil(t, got.Metadata.CreationTimestamp)
	require.Equal(t, v1alpha1.KindRepo, got.Kind)
	require.Equal(t, r.Spec, got.Spec)

	st := v1alpha1.RepositoryStatus{Phase: v1alpha1.PhaseReady, RunningJobs: 2}
	require.NoError(t, s.UpdateStatus(ctx, "app", st))

	// Same spec (status in the input is ignored): generation unchanged.
	r.Status = v1alpha1.RepositoryStatus{Phase: v1alpha1.PhaseBlocked}
	r.Metadata.Labels = map[string]string{"team": "x"}
	got, err = s.UpsertRepository(ctx, r)
	require.NoError(t, err)
	require.EqualValues(t, 1, got.Metadata.Generation)
	require.Equal(t, st, got.Status)
	require.Equal(t, "x", got.Metadata.Labels["team"])

	// Spec change bumps generation, keeps status.
	r.Spec.MaxConcurrentJobs = 3
	got, err = s.UpsertRepository(ctx, r)
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Metadata.Generation)
	require.Equal(t, st, got.Status)

	list, err := s.ListRepositories(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)

	require.ErrorIs(t, s.UpdateStatus(ctx, "missing", st), core.ErrNotFound)
	_, err = s.GetRepository(ctx, "missing")
	require.ErrorIs(t, err, core.ErrNotFound)
	require.ErrorIs(t, s.DeleteRepository(ctx, "missing"), core.ErrNotFound)
}

func TestRunnersLifecycle(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, Options{RunnerRetention: 2})
	_, err := s.UpsertRepository(ctx, repo("app"))
	require.NoError(t, err)

	require.ErrorIs(t, s.PutRunner(ctx, core.RunnerRecord{ID: "x", RepoName: "nope", State: "starting"}), core.ErrNotFound)

	t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i := range 4 {
		started := t0.Add(time.Duration(i) * time.Minute)
		require.NoError(t, s.PutRunner(ctx, core.RunnerRecord{
			ID: fmt.Sprintf("r%d", i), RepoName: "app", State: "busy", TicketMem: 1 << 30,
			CreatedAt: started, StartedAt: &started, JobName: "test",
		}))
	}
	active, err := s.ListRunners(ctx, true)
	require.NoError(t, err)
	require.Len(t, active, 4)
	require.Equal(t, "r0", active[0].ID)
	require.Equal(t, t0, *active[0].StartedAt)
	require.Nil(t, active[0].ExitCode)

	require.NoError(t, s.FinishRunner(ctx, "r0", core.ExitInfo{ExitCode: 0, FinishedAt: t0.Add(time.Hour)}))
	require.NoError(t, s.FinishRunner(ctx, "r1", core.ExitInfo{ExitCode: 66, Infra: true, Reason: "register failed", FinishedAt: t0.Add(2 * time.Hour)}))
	require.NoError(t, s.FinishRunner(ctx, "r2", core.ExitInfo{ExitCode: 0, FinishedAt: t0.Add(3 * time.Hour)}))
	require.ErrorIs(t, s.FinishRunner(ctx, "nope", core.ExitInfo{}), core.ErrNotFound)

	all, err := s.ListRunners(ctx, false)
	require.NoError(t, err)
	byID := map[string]core.RunnerRecord{}
	for _, r := range all {
		byID[r.ID] = r
	}
	// Retention 2: the oldest finished runner (r0) was pruned.
	require.NotContains(t, byID, "r0")
	require.Equal(t, StateFailed, byID["r1"].State)
	require.True(t, byID["r1"].Infra)
	require.Equal(t, 66, *byID["r1"].ExitCode)
	require.Equal(t, StateDone, byID["r2"].State)
	require.Equal(t, "busy", byID["r3"].State)

	active, err = s.ListRunners(ctx, true)
	require.NoError(t, err)
	require.Len(t, active, 1)

	// The job result survives FinishRunner and a later PutRunner without
	// one; a late completion can still set it on a finished runner.
	require.NoError(t, s.PutRunner(ctx, core.RunnerRecord{ID: "r3", RepoName: "app", State: "busy", JobResult: "succeeded"}))
	require.NoError(t, s.FinishRunner(ctx, "r3", core.ExitInfo{ExitCode: 0, FinishedAt: t0.Add(4 * time.Hour)}))
	require.NoError(t, s.PutRunner(ctx, core.RunnerRecord{ID: "r3", RepoName: "app", State: StateDone}))
	require.NoError(t, s.SetRunnerJobResult(ctx, "r2", "canceled"))
	require.ErrorIs(t, s.SetRunnerJobResult(ctx, "nope", "failed"), core.ErrNotFound)
	all, err = s.ListRunners(ctx, false)
	require.NoError(t, err)
	byID = map[string]core.RunnerRecord{}
	for _, r := range all {
		byID[r.ID] = r
	}
	require.Equal(t, "succeeded", byID["r3"].JobResult)
	require.Equal(t, "canceled", byID["r2"].JobResult)

	// Deleting the repo removes runners but keeps events.
	require.NoError(t, s.AppendEvent(ctx, core.Event{RepoName: "app", Reason: "Applied", Message: "created"}))
	require.NoError(t, s.DeleteRepository(ctx, "app"))
	all, err = s.ListRunners(ctx, false)
	require.NoError(t, err)
	require.Empty(t, all)
	ev, err := s.ListEvents(ctx, "app", 10)
	require.NoError(t, err)
	require.Len(t, ev, 1)
}

func TestEventsRetentionAndOrder(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t, Options{EventRetention: 5})
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i := range 12 {
		require.NoError(t, s.AppendEvent(ctx, core.Event{
			Time: base.Add(time.Duration(i) * time.Second), RepoName: "a", Type: core.EventNormal,
			Reason: "R", Message: fmt.Sprint(i),
		}))
	}
	require.NoError(t, s.AppendEvent(ctx, core.Event{RepoName: "b", Type: core.EventWarning, Reason: "W", Message: "b0"}))
	require.NoError(t, s.AppendEvent(ctx, core.Event{Reason: "Started", Message: "system"}))

	var n int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE repo = 'a'`).Scan(&n))
	require.Equal(t, 5, n)

	ev, err := s.ListEvents(ctx, "a", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"9", "10", "11"}, messages(ev))
	require.Equal(t, base.Add(11*time.Second), ev[2].Time)

	all, err := s.ListEvents(ctx, "", 0)
	require.NoError(t, err)
	require.Len(t, all, 7)
	require.Equal(t, "system", all[6].Message)
	require.Equal(t, core.EventNormal, all[6].Type, "empty type defaults to Normal")
}

func messages(ev []core.Event) []string {
	out := make([]string, len(ev))
	for i, e := range ev {
		out[i] = e.Message
	}
	return out
}

func TestConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	s, path := newStore(t, Options{EventRetention: 50})
	// A second handle on the same file exercises cross-connection locking
	// (busy_timeout), as a CLI reading state.db alongside lanternd would.
	other, err := New(ctx, path, Options{}, nil)
	require.NoError(t, err)
	defer other.Close()

	const workers, iterations = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*iterations*3)
	for w := range workers {
		wg.Go(func() {
			name := fmt.Sprintf("repo-%d", w%3)
			for i := range iterations {
				r := repo(name)
				r.Spec.MaxConcurrentJobs = i
				if _, err := s.UpsertRepository(ctx, r); err != nil {
					errs <- err
				}
				if err := s.AppendEvent(ctx, core.Event{RepoName: name, Reason: "Tick", Message: fmt.Sprint(i)}); err != nil {
					errs <- err
				}
				if _, err := other.ListRepositories(ctx); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	list, err := s.ListRepositories(ctx)
	require.NoError(t, err)
	require.Len(t, list, 3)
	ev, err := s.ListEvents(ctx, "repo-0", 1000)
	require.NoError(t, err)
	require.Len(t, ev, 50)
}

func TestInvalidPath(t *testing.T) {
	_, err := New(context.Background(), "state.db?mode=memory", Options{}, nil)
	require.Error(t, err)
	_, err = New(context.Background(), filepath.Join(t.TempDir(), "missing", "dir", "state.db"), Options{}, nil)
	require.Error(t, err)
}
