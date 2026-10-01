// Package store persists Lantern's desired state, status, runners and events
// in a single SQLite database (pure Go, no cgo).
//
// The database runs in WAL mode so readers never block the writer. Writes are
// additionally serialised by a mutex: SQLite allows one writer at a time, and
// queueing in-process is cheaper and more predictable than spinning on
// SQLITE_BUSY.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// Defaults for Options.
const (
	DefaultEventRetention  = 500
	DefaultRunnerRetention = 200
	defaultEventLimit      = 100
	busyTimeout            = 5 * time.Second
)

// Runner states that mark a finished runner.
const (
	StateDone   = "done"
	StateFailed = "failed"
)

// Options tunes retention. Zero values select the defaults.
type Options struct {
	// EventRetention is how many events are kept per repository (and for
	// system events). Older ones are pruned as new ones are inserted.
	EventRetention int
	// RunnerRetention is how many finished runners are kept per repository.
	RunnerRetention int
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Store implements core.Store on SQLite.
type Store struct {
	db   *sql.DB
	mu   sync.Mutex // serialises writers
	opts Options
	log  *slog.Logger
}

var _ core.Store = (*Store)(nil)

// New opens (creating if needed) the database at path and applies pending
// migrations.
func New(ctx context.Context, path string, opts Options, logger *slog.Logger) (*Store, error) {
	if path == "" || strings.ContainsRune(path, '?') {
		return nil, fmt.Errorf("store: invalid database path %q", path)
	}
	if opts.EventRetention <= 0 {
		opts.EventRetention = DefaultEventRetention
	}
	if opts.RunnerRetention <= 0 {
		opts.RunnerRetention = DefaultRunnerRetention
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(1)")
	// BEGIN IMMEDIATE takes the write lock up front, so a transaction never
	// fails half-way with SQLITE_BUSY when upgrading from read to write.
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	s := &Store{db: db, opts: opts, log: logger}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// write runs fn in a transaction while holding the writer mutex.
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) now() time.Time { return s.opts.Now().UTC() }

// ---------- Repositories ----------

type repoMeta struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// UpsertRepository creates or updates r's metadata and spec. Generation
// starts at 1 and increments only when the canonical spec JSON changes.
// Status is never taken from r: it is preserved (or empty for new repos).
func (s *Store) UpsertRepository(ctx context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error) {
	name := r.Metadata.Name
	if name == "" {
		return v1alpha1.Repository{}, errors.New("store: upsert repository: metadata.name is empty")
	}
	spec, err := json.Marshal(r.Spec)
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("store: encode spec of %s: %w", name, err)
	}
	meta, err := json.Marshal(repoMeta{Labels: r.Metadata.Labels, Annotations: r.Metadata.Annotations})
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("store: encode metadata of %s: %w", name, err)
	}
	now := s.now().UnixNano()
	err = s.write(ctx, func(tx *sql.Tx) error {
		var oldSpec string
		var gen int64
		err := tx.QueryRowContext(ctx, `SELECT spec, generation FROM repositories WHERE name = ?`, name).Scan(&oldSpec, &gen)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx,
				`INSERT INTO repositories (name, meta, spec, generation, created, updated) VALUES (?, ?, ?, 1, ?, ?)`,
				name, meta, spec, now, now)
			return err
		case err != nil:
			return err
		}
		if oldSpec != string(spec) {
			gen++
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE repositories SET meta = ?, spec = ?, generation = ?, updated = ? WHERE name = ?`,
			meta, spec, gen, now, name)
		return err
	})
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("store: upsert repository %s: %w", name, err)
	}
	return s.GetRepository(ctx, name)
}

const repoColumns = `name, meta, spec, status, generation, created`

// GetRepository returns the named repository or core.ErrNotFound.
func (s *Store) GetRepository(ctx context.Context, name string) (v1alpha1.Repository, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+repoColumns+` FROM repositories WHERE name = ?`, name)
	r, err := scanRepo(row)
	if errors.Is(err, sql.ErrNoRows) {
		return v1alpha1.Repository{}, fmt.Errorf("repository %q: %w", name, core.ErrNotFound)
	}
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("store: get repository %s: %w", name, err)
	}
	return r, nil
}

// ListRepositories returns all repositories ordered by name.
func (s *Store) ListRepositories(ctx context.Context) ([]v1alpha1.Repository, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+repoColumns+` FROM repositories ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list repositories: %w", err)
	}
	defer rows.Close()
	var out []v1alpha1.Repository
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list repositories: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRepository removes the repository and its runner rows. Its events
// are kept for audit. Returns core.ErrNotFound if it does not exist.
func (s *Store) DeleteRepository(ctx context.Context, name string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM repositories WHERE name = ?`, name)
		if err != nil {
			return fmt.Errorf("store: delete repository %s: %w", name, err)
		}
		return requireRow(res, "repository", name)
	})
}

// UpdateStatus replaces the status of an existing repository.
func (s *Store) UpdateStatus(ctx context.Context, name string, st v1alpha1.RepositoryStatus) error {
	status, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("store: encode status of %s: %w", name, err)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE repositories SET status = ? WHERE name = ?`, status, name)
		if err != nil {
			return fmt.Errorf("store: update status of %s: %w", name, err)
		}
		return requireRow(res, "repository", name)
	})
}

type scanner interface{ Scan(dest ...any) error }

func scanRepo(sc scanner) (v1alpha1.Repository, error) {
	var (
		r                  v1alpha1.Repository
		meta, spec, status string
		created            int64
	)
	if err := sc.Scan(&r.Metadata.Name, &meta, &spec, &status, &r.Metadata.Generation, &created); err != nil {
		return r, err
	}
	var m repoMeta
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		return r, fmt.Errorf("decode metadata of %s: %w", r.Metadata.Name, err)
	}
	if err := json.Unmarshal([]byte(spec), &r.Spec); err != nil {
		return r, fmt.Errorf("decode spec of %s: %w", r.Metadata.Name, err)
	}
	if err := json.Unmarshal([]byte(status), &r.Status); err != nil {
		return r, fmt.Errorf("decode status of %s: %w", r.Metadata.Name, err)
	}
	r.APIVersion, r.Kind = v1alpha1.APIVersion, v1alpha1.KindRepo
	r.Metadata.Labels, r.Metadata.Annotations = m.Labels, m.Annotations
	ct := time.Unix(0, created).UTC()
	r.Metadata.CreationTimestamp = &ct
	return r, nil
}

func requireRow(res sql.Result, kind, name string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%s %q: %w", kind, name, core.ErrNotFound)
	}
	return nil
}

// ---------- Runners ----------

// PutRunner inserts or replaces a runner record. The repository must exist.
// An empty JobResult keeps the stored one: a result, once known, is final.
func (s *Store) PutRunner(ctx context.Context, r core.RunnerRecord) error {
	if r.ID == "" {
		return errors.New("store: put runner: empty id")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = s.now()
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM repositories WHERE name = ?`, r.RepoName).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("runner %s: repository %q: %w", r.ID, r.RepoName, core.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: put runner %s: %w", r.ID, err)
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO runners (id, repo, container_id, lease_id, ticket_mem, state, job_id, job_name,
			                     workflow_ref, created, started, finished, exit_code, infra, reason, job_result,
			                     memory_peak, oom_killed, memory_peak_resident, workflow_run_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				repo = excluded.repo, container_id = excluded.container_id, lease_id = excluded.lease_id,
				ticket_mem = excluded.ticket_mem, state = excluded.state, job_id = excluded.job_id,
				job_name = excluded.job_name, workflow_ref = excluded.workflow_ref, created = excluded.created,
				started = excluded.started, finished = excluded.finished, exit_code = excluded.exit_code,
				infra = excluded.infra, reason = excluded.reason,
				job_result = CASE WHEN excluded.job_result != '' THEN excluded.job_result ELSE runners.job_result END,
				memory_peak = max(excluded.memory_peak, runners.memory_peak),
				oom_killed = max(excluded.oom_killed, runners.oom_killed),
				memory_peak_resident = max(excluded.memory_peak_resident, runners.memory_peak_resident),
				workflow_run_id = CASE WHEN excluded.workflow_run_id != 0 THEN excluded.workflow_run_id ELSE runners.workflow_run_id END`,
			r.ID, r.RepoName, r.ContainerID, r.LeaseID, r.TicketMem, r.State, r.JobID, r.JobName,
			r.WorkflowRef, r.CreatedAt.UnixNano(), nanos(r.StartedAt), nanos(r.FinishedAt), r.ExitCode, r.Infra, r.Reason,
			r.JobResult, r.MemoryPeak, r.OOMKilled, r.MemoryPeakResident, r.WorkflowRunID)
		if err != nil {
			return fmt.Errorf("store: put runner %s: %w", r.ID, err)
		}
		return nil
	})
}

const runnerColumns = `id, repo, container_id, lease_id, ticket_mem, state, job_id, job_name,
	workflow_ref, created, started, finished, exit_code, infra, reason, job_result, memory_peak, oom_killed,
	memory_peak_resident, workflow_run_id`

// ListRunners returns runners ordered by creation time. With activeOnly,
// finished (done/failed) runners are omitted.
func (s *Store) ListRunners(ctx context.Context, activeOnly bool) ([]core.RunnerRecord, error) {
	query := `SELECT ` + runnerColumns + ` FROM runners`
	if activeOnly {
		query += ` WHERE state NOT IN ('` + StateDone + `', '` + StateFailed + `')`
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY created, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list runners: %w", err)
	}
	defer rows.Close()
	var out []core.RunnerRecord
	for rows.Next() {
		var (
			r                          core.RunnerRecord
			created                    int64
			started, finished, exitRaw sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &r.RepoName, &r.ContainerID, &r.LeaseID, &r.TicketMem, &r.State, &r.JobID,
			&r.JobName, &r.WorkflowRef, &created, &started, &finished, &exitRaw, &r.Infra, &r.Reason, &r.JobResult,
			&r.MemoryPeak, &r.OOMKilled, &r.MemoryPeakResident, &r.WorkflowRunID); err != nil {
			return nil, fmt.Errorf("store: list runners: %w", err)
		}
		r.CreatedAt = time.Unix(0, created).UTC()
		r.StartedAt, r.FinishedAt = timePtr(started), timePtr(finished)
		if exitRaw.Valid {
			code := int(exitRaw.Int64)
			r.ExitCode = &code
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetRunnerJobResult records the GitHub result of the runner's job without
// touching the rest of the record, so a completion that arrives after the
// runner exited does not undo FinishRunner.
func (s *Store) SetRunnerJobResult(ctx context.Context, id, result string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE runners SET job_result = ? WHERE id = ?`, result, id)
		if err != nil {
			return fmt.Errorf("store: set job result of runner %s: %w", id, err)
		}
		return requireRow(res, "runner", id)
	})
}

// FinishRunner records a runner's exit. The state becomes "failed" for
// infrastructure failures, OOM kills and non-zero exits, else "done". Old
// finished runners of the same repository beyond RunnerRetention are pruned.
func (s *Store) FinishRunner(ctx context.Context, id string, exit core.ExitInfo) error {
	finished := exit.FinishedAt
	if finished.IsZero() {
		finished = s.now()
	}
	state := StateDone
	if exit.Infra || exit.OOMKilled || exit.ExitCode != 0 {
		state = StateFailed
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var repo string
		err := tx.QueryRowContext(ctx, `
			UPDATE runners SET state = ?, finished = ?, exit_code = ?, infra = ?, reason = ?,
				container_id = CASE WHEN ? != '' THEN ? ELSE container_id END,
				memory_peak = max(?, memory_peak), oom_killed = ?,
				memory_peak_resident = max(?, memory_peak_resident)
			WHERE id = ? RETURNING repo`,
			state, finished.UnixNano(), exit.ExitCode, exit.Infra, exit.Reason,
			exit.ContainerID, exit.ContainerID, exit.MemoryPeak, exit.OOMKilled, exit.MemoryPeakResident, id).Scan(&repo)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("runner %q: %w", id, core.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: finish runner %s: %w", id, err)
		}
		_, err = tx.ExecContext(ctx, `
			DELETE FROM runners WHERE repo = ? AND state IN (?, ?) AND id NOT IN (
				SELECT id FROM runners WHERE repo = ? AND state IN (?, ?)
				ORDER BY finished DESC, id DESC LIMIT ?)`,
			repo, StateDone, StateFailed, repo, StateDone, StateFailed, s.opts.RunnerRetention)
		if err != nil {
			return fmt.Errorf("store: prune runners of %s: %w", repo, err)
		}
		return nil
	})
}

// ---------- Events ----------

// AppendEvent stores e and prunes the oldest events of the same repository
// beyond EventRetention in the same transaction.
func (s *Store) AppendEvent(ctx context.Context, e core.Event) error {
	if e.Time.IsZero() {
		e.Time = s.now()
	}
	if e.Type == "" {
		e.Type = core.EventNormal
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO events (time, repo, type, reason, message) VALUES (?, ?, ?, ?, ?)`,
			e.Time.UnixNano(), e.RepoName, string(e.Type), e.Reason, e.Message)
		if err != nil {
			return fmt.Errorf("store: append event: %w", err)
		}
		// Ids grow monotonically, so the id EventRetention places back from
		// the newest bounds the window to delete; the (repo, id) index makes
		// this a short range scan.
		_, err = tx.ExecContext(ctx, `
			DELETE FROM events WHERE repo = ? AND id <= (
				SELECT id FROM events WHERE repo = ? ORDER BY id DESC LIMIT 1 OFFSET ?)`,
			e.RepoName, e.RepoName, s.opts.EventRetention)
		if err != nil {
			return fmt.Errorf("store: prune events: %w", err)
		}
		return nil
	})
}

// ListEvents returns the newest limit events in chronological order. An
// empty repoName lists events of all repositories and the system. limit <= 0
// selects a default of 100.
func (s *Store) ListEvents(ctx context.Context, repoName string, limit int) ([]core.Event, error) {
	if limit <= 0 {
		limit = defaultEventLimit
	}
	query := `SELECT time, repo, type, reason, message FROM events`
	args := []any{}
	if repoName != "" {
		query += ` WHERE repo = ?`
		args = append(args, repoName)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	defer rows.Close()
	var out []core.Event
	for rows.Next() {
		var (
			e  core.Event
			ts int64
			ty string
		)
		if err := rows.Scan(&ts, &e.RepoName, &ty, &e.Reason, &e.Message); err != nil {
			return nil, fmt.Errorf("store: list events: %w", err)
		}
		e.Time, e.Type = time.Unix(0, ts).UTC(), core.EventType(ty)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	slices.Reverse(out)
	return out, nil
}

// ---------- Workflow run metadata cache ----------

const workflowRunColumns = `head_sha, head_branch, pr_number, pr_title, pr_url, commit_message, event,
	display_title, html_url, status, conclusion, fetched`

// GetWorkflowRun returns the cached metadata of one GitHub workflow run, or
// false if it has never been fetched for this repository.
func (s *Store) GetWorkflowRun(ctx context.Context, repo string, runID int64) (core.WorkflowRun, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+workflowRunColumns+` FROM workflow_runs WHERE repo = ? AND run_id = ?`, repo, runID)
	run, err := scanWorkflowRun(row, repo, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return core.WorkflowRun{}, false, nil
	}
	if err != nil {
		return core.WorkflowRun{}, false, fmt.Errorf("store: get workflow run %d of %s: %w", runID, repo, err)
	}
	return run, true, nil
}

// ListWorkflowRuns returns the cached metadata of every runID already
// fetched for repo, keyed by run id. Ids with no cached row are left out,
// never an error: the caller fetches them lazily.
func (s *Store) ListWorkflowRuns(ctx context.Context, repo string, runIDs []int64) (map[int64]core.WorkflowRun, error) {
	out := map[int64]core.WorkflowRun{}
	ids := slices.Compact(slices.Sorted(slices.Values(runIDs)))
	ids = slices.DeleteFunc(ids, func(id int64) bool { return id == 0 })
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, repo)
	placeholders := make([]string, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := `SELECT run_id, ` + workflowRunColumns + ` FROM workflow_runs WHERE repo = ? AND run_id IN (` +
		strings.Join(placeholders, ",") + `)`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list workflow runs of %s: %w", repo, err)
	}
	defer rows.Close()
	for rows.Next() {
		var runID int64
		run, err := scanWorkflowRunWithID(rows, repo, &runID)
		if err != nil {
			return nil, fmt.Errorf("store: list workflow runs of %s: %w", repo, err)
		}
		out[runID] = run
	}
	return out, rows.Err()
}

// PutWorkflowRun inserts or replaces the cached metadata of one workflow run.
// The repository must exist.
func (s *Store) PutWorkflowRun(ctx context.Context, repo string, run core.WorkflowRun) error {
	if run.RunID == 0 {
		return errors.New("store: put workflow run: run id is 0")
	}
	fetched := run.FetchedAt
	if fetched.IsZero() {
		fetched = s.now()
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM repositories WHERE name = ?`, repo).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("workflow run %d: repository %q: %w", run.RunID, repo, core.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: put workflow run %d of %s: %w", run.RunID, repo, err)
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO workflow_runs (repo, run_id, head_sha, head_branch, pr_number, pr_title, pr_url,
			                           commit_message, event, display_title, html_url, status, conclusion, fetched)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo, run_id) DO UPDATE SET
				head_sha = excluded.head_sha, head_branch = excluded.head_branch, pr_number = excluded.pr_number,
				pr_title = excluded.pr_title, pr_url = excluded.pr_url, commit_message = excluded.commit_message,
				event = excluded.event, display_title = excluded.display_title, html_url = excluded.html_url,
				status = excluded.status, conclusion = excluded.conclusion, fetched = excluded.fetched`,
			repo, run.RunID, run.HeadSHA, run.HeadBranch, run.PRNumber, run.PRTitle, run.PRURL,
			run.CommitMessage, run.Event, run.DisplayTitle, run.HTMLURL, run.Status, run.Conclusion, fetched.UnixNano())
		if err != nil {
			return fmt.Errorf("store: put workflow run %d of %s: %w", run.RunID, repo, err)
		}
		return nil
	})
}

func scanWorkflowRun(sc scanner, _ string, runID int64) (core.WorkflowRun, error) {
	var (
		run     core.WorkflowRun
		fetched int64
	)
	if err := sc.Scan(&run.HeadSHA, &run.HeadBranch, &run.PRNumber, &run.PRTitle, &run.PRURL,
		&run.CommitMessage, &run.Event, &run.DisplayTitle, &run.HTMLURL, &run.Status, &run.Conclusion, &fetched); err != nil {
		return core.WorkflowRun{}, err
	}
	run.RunID = runID
	run.FetchedAt = time.Unix(0, fetched).UTC()
	return run, nil
}

func scanWorkflowRunWithID(sc scanner, _ string, runID *int64) (core.WorkflowRun, error) {
	var (
		run     core.WorkflowRun
		fetched int64
	)
	if err := sc.Scan(runID, &run.HeadSHA, &run.HeadBranch, &run.PRNumber, &run.PRTitle, &run.PRURL,
		&run.CommitMessage, &run.Event, &run.DisplayTitle, &run.HTMLURL, &run.Status, &run.Conclusion, &fetched); err != nil {
		return core.WorkflowRun{}, err
	}
	run.RunID = *runID
	run.FetchedAt = time.Unix(0, fetched).UTC()
	return run, nil
}

func nanos(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixNano()
}

func timePtr(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.Unix(0, n.Int64).UTC()
	return &t
}
