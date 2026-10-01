# Console build contract

Two engineers build the web console in parallel against this document. Nobody changes it except the lead. If something is wrong, report it instead.

The approved look is in `docs/console/design-v4.html`, where colours, radii, type and every screen are final. Brand tokens come from that file's `:root` block. `design.md` is the underlying guideline.

## Decisions (final)
- **Address:** the console listens on `127.0.0.1:9480` by default. Config: `console.addr`; `"off"` disables it.
- **Auth:** one API key, with no user accounts.
  - The key file is `<CredentialsDir>/console.key` (default `/etc/lantern/credentials/console.key`, the only /etc path the hardened unit lets the daemon write). Mode 0600, owned by the daemon user; operators read it with `lanternctl ui key` over the group-restricted socket. It is created on first start with the format `lk_` + 32 random bytes base64url.
  - `lanternctl ui key` prints the key and `lanternctl ui key --rotate` replaces it. Both go through the control socket, which is already restricted to the `lantern` group.
  - The browser signs in with `POST /api/session {"key": "..."}`. The server sets an HttpOnly, SameSite=Strict, Path=/ cookie `lantern_session`. The cookie value is an HMAC-SHA256 over the expiry, keyed by the API key, so rotating the key invalidates every session. It lasts 7 days, or only the browser session when `remember: false`.
  - Every mutating request must also carry the header `X-Lantern-Console: 1` (CSRF guard).
  - `Authorization: Bearer <key>` is accepted too, for scripts.
- **GitHub-hosted jobs** (`ubuntu-*` etc.): the console only shows the one-line change. Lantern never writes to the repository.
- **Jobs added to a workflow later:** chosen per repo during onboarding. The default is `auto`.

## API additions (Go)

### `api/v1alpha1`: additive
```go
// in RepositorySpec
Jobs JobsSpec `json:"jobs,omitempty"`

type NewJobsPolicy string
const (
    NewJobsAuto   NewJobsPolicy = "auto"   // default
    NewJobsManual NewJobsPolicy = "manual"
)
type JobsSpec struct {
    // NewJobs decides jobs not listed in Known (added to a workflow later).
    NewJobs NewJobsPolicy `json:"newJobs,omitempty"`
    // Run lists "workflow-file.yml:job-id" keys Lantern accepts.
    Run []string `json:"run,omitempty"`
    // Known lists every Lantern-compatible key that existed when the
    // selection was made, so an unticked job can be told apart from a new one.
    Known []string `json:"known,omitempty"`
}
```

**Accept rule**, for a job offered by GitHub that resolves to key `k`:
- If `Run` and `Known` are both empty, accept. This is the old behaviour.
- If `k ∈ Run`, accept.
- If `k ∈ Known` and `k ∉ Run`, reject. The job is left for other runners.
- Otherwise the job is new: accept iff `NewJobs == auto`.
- A job whose key can't be resolved is treated as new.

**Resolving a key:** a `scaleset.JobAvailable` carries `JobWorkflowRef` (`owner/repo/.github/workflows/<file>@<ref>`) and `JobDisplayName`. The controller maps `(file, display name)` to a job id using the latest preflight job list:
- Match on the job's `name:` if it is set, otherwise on the id.
- A matrix display name has the form `"<name> (<values>)"`, so match on that prefix.

### `internal/core`: additive
```go
// PreflightResult gains:
Jobs []JobInfo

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
```
`RepositoryStatus` gains `Jobs []core.JobInfo` too, stored with the other preflight results. Keep v1alpha1 free of a core import by copying the struct as `v1alpha1.JobInfo` with the same JSON, and add a `NewJobs []string` field that lists compatible keys absent from `Known`.

## HTTP API used by the console
All routes are under `/api`, and all are JSON. Errors use `{"error": "...", "code": "..."}`, as the socket API already does.

| Method & path | Auth | Purpose |
|---|---|---|
| `POST /api/session` | none | body `{key, remember}` → 204 + cookie. 401 `{"code":"bad_key"}` |
| `DELETE /api/session` | yes | sign out |
| `GET /api/status` | yes | `core.SystemStatus` (lowerCamel JSON) |
| `GET /api/repositories` | yes | `[]Repository` |
| `GET /api/repositories/{name}` | yes | `Repository` |
| `POST /api/preview` | yes | **Dry-run onboarding (nothing is stored).** Body `{"url": "https://github.com/o/r"` (or `"o/r"`), `"token": "..."` (or `"credentialRef": "..."`), `"labels": [...]` (optional; `[]` = infer)`}`. Returns `{"github": "o/r", "suggestedName": "r-lowercase", "suggestedLabels": [...], "repo": RepoInfo, "token": TokenInfo, "conditions": [...], "findings": [...], "jobs": [JobInfo]}`. When labels are empty, it infers them from the most common self-hosted label set across jobs (e.g. `[self-hosted, lighthouse-ci]`), falling back to `[self-hosted, lantern]`. |
| `POST /api/repositories` | yes | **Create or update.** Body `{"repository": Repository, "token": "..."}`. The token is optional. When present it is stored as credential `<name>-token` and `spec.credentialRef` is set to that ref. Returns `{result: created\|configured\|unchanged, repository}`. |
| `PATCH /api/repositories/{name}/jobs` | yes | body `JobsSpec` → updated Repository |
| `PUT /api/repositories/{name}/token` | yes | body `{token}` → replaces that repo's credential and re-runs preflight |
| `POST /api/repositories/{name}/preflight` | yes | re-run the checks |
| `POST /api/repositories/{name}/suspend` / `resume` | yes | sets `spec.suspend` |
| `POST /api/repositories/{name}/cache/purge` | yes | clear the cache |
| `DELETE /api/repositories/{name}` | yes | delete |
| `GET /api/repositories/{name}/runners?limit=50` | yes | `[]RunnerRecord` (newest first; includes finished) |
| `GET /api/repositories/{name}/runs?limit=50` | yes | The Runs tab's pre-grouped tree. See below. |
| `GET /api/repositories/{name}/events?limit=50` | yes | `[]Event` |
| `GET /api/runners` | yes | active runners, all repos |
| `GET /api/events?limit=50` | yes | all events |
| `GET /api/credentials` | yes | `[]string` refs |

### Runs tab grouping (`GET /api/repositories/{name}/runs`)

The flat job list has no human context (no commit, PR, branch or run grouping). This endpoint returns the tree the Runs tab renders directly, grouped server-side: **PR (or branch, or Scheduled/Manual) → commit → workflow run → job**.

```json
{
  "groups": [
    {
      "kind": "pr",
      "key": "pr-9",
      "title": "Fix the flaky test",
      "branch": "fix-flaky",
      "prNumber": 9,
      "url": "https://github.com/o/r/pull/9",
      "expanded": true,
      "commits": [
        {
          "sha": "cccccc1", "fullSHA": "cccccc1111111111...",
          "message": "Address review comments",
          "url": "https://github.com/o/r/commit/cccccc1111111111...",
          "expanded": true,
          "runs": [
            {
              "runID": 100, "workflow": "ci.yml", "status": "completed", "conclusion": "success",
              "url": "https://github.com/o/r/actions/runs/100",
              "jobs": [ /* RunnerRecord, exactly as /runners today */ ]
            }
          ]
        }
      ],
      "moreCommits": 0
    }
  ],
  "ungrouped": [ /* RunnerRecord with no job yet, or a run id not resolved yet */ ]
}
```

`kind` is `pr` (a `pull_request*` event with a PR number), `branch` (a `push` to a named branch), `scheduled` (`schedule`, or any other event with no branch), or `manual` (`workflow_dispatch`). Only the most recently active group, and each group's newest commit, default `expanded: true`; everything else defaults collapsed. A group's commits beyond 8 collapse into `moreCommits`. `ungrouped` is the fallback: a job whose runner has no `workflowRunID` yet (no job assigned), or whose run id has no resolved metadata yet — never a blank gap, never a blocked request.

**Where the grouping data comes from:** a scaleset job message carries `WorkflowRunID`/`JobWorkflowRef`/`JobDisplayName` but not the commit, branch, PR or run status. `internal/controller` now persists `WorkflowRunID` on `RunnerRecord` (from `JobStarted`) and resolves the rest lazily via `core.GitHub.GetWorkflowRun` (`GET /repos/{o}/{r}/actions/runs/{id}`), one call per distinct run id, cached in the `workflow_runs` table keyed by `(repo, run_id)`. A terminal run (`status: completed`) is cached forever; a non-terminal one is re-enqueued on the next `WorkflowRuns` call. Fetches run on a small bounded worker pool (4 workers, 256-deep queue, dropped and retried later if full) so a burst of unresolved runs can never turn into an unbounded burst of GitHub requests, and the console never blocks on GitHub's latency inside a request.

Socket API additions, for lanternctl: `GET /v1/console/key` and `POST /v1/console/key/rotate`.

Static assets are served at `/` from `internal/console/web` via `go:embed`, with SPA fallback to `index.html` for non-`/api` paths. Security headers:
- a strict CSP with no inline script: `default-src 'self'`, and styles from `'self'` plus `https://fonts.googleapis.com`, `https://fonts.gstatic.com`
- `X-Frame-Options: DENY`
- `Referrer-Policy: no-referrer`

## Frontend (internal/console/web)
- Plain HTML, CSS and ES modules, with no build step and no framework. Files: `index.html`, `app.css`, `app.js`, `views/*.js`, `lib/*.js`.
- Hash-free history routing:
  - `/sign-in`
  - `/` (overview)
  - `/repos`
  - `/repos/new` (wizard state kept in memory, with steps `link`, `verify`, `jobs`, `review`)
  - `/repos/:name` (tabs `runs`, `jobs`, `checks`, `settings`)
  - `/runners`
  - `/settings`
- **Fonts:** Inter from Google Fonts, with a system fallback stack. The page must still work offline.
- **Screens:** every screen in design-v4, plus the Runners and Settings pages. Settings covers tokens (list, replace), host capacity (read-only), and signing out.
- **Behaviour:**
  - poll `/api/status` and the current repo every 5s while the tab is visible
  - on a 401, go to `/sign-in`
  - send `X-Lantern-Console: 1` on every mutation
  - never render a token back after submission
- **GitHub token guide:** in step 1, built exactly as in design-v4 (GitHub's own UI look, scoped CSS). It is prefilled with the parsed owner and repo, and the token name is `lantern-<repo>`.
- **Step 3:** build it from `preview.jobs`, grouped by workflow.
  - `lantern`: tickable, ticked by default.
  - `hosted`: tickable. Ticking shows `snippet`, but the job is not added to `Run` (it can't run here until the change is committed); instead the choice is kept in UI state.
  - `unserved` / `elsewhere` / `deploy`: not tickable. They show the message and a choice between "served by a runner elsewhere" (added to `spec.ignoreJobs`) and "remind me later".
  - `unresolved`: a warning.
  - The new-jobs radio defaults to auto.
  - Saving writes `spec.jobs.run` (ticked lantern keys), `spec.jobs.known` (all lantern keys) and `spec.jobs.newJobs`.
- **Accessibility:** keyboard navigation, focus rings (see design-v4), labels on every input, contrast at least AA. Respect `prefers-reduced-motion`.
