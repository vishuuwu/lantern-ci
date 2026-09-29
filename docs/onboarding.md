# Onboarding a repository

Onboarding takes four steps:

1. Give Lantern a GitHub credential.
2. Describe the repository in YAML.
3. `lanternctl apply`.
4. Read `describe` until the repository is `Ready`.

For repositories that already use self-hosted labels, that is all: their jobs start landing on Lantern. For repositories on GitHub-hosted runners, add one line to the workflow and use `cutover` / `rollback` as a switch.

## 1. Credential: GitHub App or fine-grained PAT

| | GitHub App (recommended) | Fine-grained PAT |
|---|---|---|
| Expiry | none (short-lived installation tokens are minted as needed) | at most 1 year; Lantern alerts 7 days before |
| Tied to a person | no | yes (leaves with the person) |
| Scope | the repositories the App is installed on | the repositories selected on the token |
| Org approval | installing the App | the org may need to approve the token |
| Setup | a few more clicks, once per org | quick |

Classic PATs work but grant far more than needed; avoid them.

### Permissions

Grant exactly these **repository** permissions:

| Permission | Access | Why |
|---|---|---|
| Administration | **Read and write** | create the runner scale set, mint JIT runner configs, delete stale runners |
| Actions | **Read** (Read and write only for a `dispatch` canary) | read workflows and runs; write to trigger `workflow_dispatch` |
| Contents | **Read** | fetch `.github/workflows/*` for the compatibility check |
| Metadata | **Read** (mandatory, selected automatically) | repository lookup |
| Variables | **Read and write** (only if you use `cutover` / `rollback`) | set or delete the `LANTERN_RUNNER` repository variable |

No organization or account permissions are needed.

The `PermissionsSufficient` check probes Administration:write, Actions:read and Contents:read with harmless requests. Actions:write and Variables:write cannot be verified without side effects. They are checked when first used (dispatch canary, cutover), and `describe` reminds you (`CutoverPermission`).

### Create a fine-grained PAT

1. GitHub → Settings → Developer settings → Personal access tokens → Fine-grained tokens → **Generate new token**.
2. **Resource owner**: the org (or user) that owns the repository. **Expiration**: as your policy allows.
3. **Repository access**: *Only select repositories*, pick the repositories.
4. **Permissions**: as in the table above.
5. If the org requires approval, an owner approves it under Org settings → Personal access tokens → Pending requests. Until then GitHub answers 404, and `RepoAccessible` says so.

Store it (the secret is read from stdin or a file, never from arguments):

```bash
lanternctl creds set myrepo-pat --pat-stdin < token.txt && shred -u token.txt
```

### Create a GitHub App

1. Org settings → Developer settings → GitHub Apps → **New GitHub App**. Pick any name and homepage URL, and **uncheck Webhook → Active** (Lantern long-polls; it needs no webhook).
2. **Repository permissions**: as in the table above. Where can this App be installed: *Only on this account*.
3. Create it. Note the **Client ID** and generate a **private key** (`.pem`).
4. **Install App** → choose the repositories. The installation ID is the number at the end of the installation's URL (`.../installations/<ID>`).

```bash
lanternctl creds set acme-app --app-client-id Iv23li... --installation-id 12345678 \
    --private-key-file acme-lantern.pem
```

One App credential can serve every repository it is installed on.

Credentials are encrypted at rest with the host-sealed key ([install.md](install.md#credentials-key)). Runners never see them: each job receives only a single-use JIT config. `lanternctl creds list` shows refs, never secrets. Rotation is just another `creds set` with the same ref.

## 2. Describe the repository

Generate a commented starter:

```bash
lanternctl init repo notetaker --github acme/notetaker --credential notetaker-pat \
    --labels self-hosted,notetaker-ci > notetaker.yaml
```

Every field:

```yaml
apiVersion: lantern.dev/v1alpha1
kind: Repository
metadata:
  name: notetaker              # Lantern's name for it (DNS-safe; used in runner names lnt-<name>-<id>)
  labels: {team: ml}           # optional, free-form
spec:
  github: acme/notetaker       # REQUIRED: owner/name
  # githubURL: https://ghe.example.com   # GitHub Enterprise Server only
  credentialRef: notetaker-pat # REQUIRED: a ref stored with `lanternctl creds set`
  labels: [self-hosted, notetaker-ci]
  # The runner labels. A job runs here when ALL of its runs-on labels are in
  # this list. Use the labels your workflows already target. Never list
  # GitHub-hosted labels (ubuntu-latest...); they'd steal jobs meant for GitHub.
  # Default: [self-hosted, lantern] (lantern.yaml defaults.labels).
  runnerGroup: default         # GitHub runner group (org-level groups need org admin to create)
  profile: default             # light | default | heavy | any profile in lantern.yaml
  maxConcurrentJobs: 8         # cap for this repo; 0 = lantern.yaml defaults.maxConcurrentJobs
  # image: registry.example.com/custom-runner:1.2   # override the runner image
  env:                         # extra NON-secret env for every job (use GitHub secrets for secrets)
    TZ: UTC
  cache:
    enabled: true              # warm per-repo caches (inner docker layers, package caches)
    maxLeases: 4               # cache dirs in the pool; each job leases one exclusively
    maxBytes: 40Gi             # cap for this repo's pool
  warmPool:
    min: 0                     # 0 (default): disabled, no idle runners kept ready
    # min: 2                   # keep 2 idle, pre-registered runners ready so jobs skip the
                                # ~20-30s cold start; clamped to lantern.yaml defaults.warmPoolMax
    # ttl: 15m                 # how long an idle warm runner may sit before it is cycled
  forkPolicy: deny
  # deny (default):   preflight fails if fork PRs could run here without approval
  # require-approval: allowed when the repo requires approval for ALL outside contributors
  # allow:            you accept the risk explicitly (see security.md)
  ignoreJobs:                  # jobs intentionally served elsewhere (e.g. deploys):
    - deploy.yml:*             #   "<file>:<job-id>" or "<file>:*"
  canary:
    mode: passive              # passive: the first real job proves it; dispatch: run a workflow; off
    # workflow: ci.yml         # dispatch mode: a workflow with `on: workflow_dispatch`
    # ref: main
    timeout: 30m
  cutover:
    variable: LANTERN_RUNNER   # the repo variable toggled by cutover/rollback
  suspend: false               # true: accept no new jobs (running jobs finish)
  jobs:                        # optional per-job selection (the console writes it)
    newJobs: auto              # auto (default): jobs added to a workflow later run here; manual: they don't
    run:                       # "<file>:<job-id>" keys Lantern accepts
      - ci.yml:tests
    known:                     # every Lantern-compatible key when the selection was made
      - ci.yml:tests
      - ci.yml:lint            # known but not in run: left for other runners
```

`spec.jobs` decides which of the jobs GitHub offers Lantern takes. Without `run` and `known`, Lantern takes every job whose `runs-on` matches its labels. With a selection:

| The offered job is... | Lantern |
|---|---|
| in `run` | takes it |
| in `known` but not in `run` | leaves it for other runners (event `JobSkipped`) |
| in neither (added later), or not recognisable | takes it when `newJobs: auto`, leaves it when `manual` |

Lantern recognises a job from its workflow file and display name, using the job list of the last preflight (`status.jobs`). `status.newJobs` lists Lantern-compatible jobs that are not in `known` yet, so you can decide about them.

The profiles (from `lantern.yaml`) set the per-job reservation used for admission, plus the hard limits:

| Profile | Reserve | Memory limit | CPUs | Disk quota |
|---|---|---|---|---|
| light | 1Gi | 2Gi | 2 | 15Gi |
| default | 2Gi | 4Gi | 4 | 25Gi |
| heavy | 4Gi | 8Gi | 6 | 40Gi |

`spec.warmPool.min` keeps that many idle, pre-registered runners ready at all times, even with no job queued, so a job assigned to one starts instantly instead of paying the cold-start tax. A warm runner is exactly like any other: single job, then replaced. It costs the same memory reservation as a real job of the repository's profile, is strictly lower priority (a real job evicts an idle warm one if the budget is tight rather than waiting behind it), and is torn down after `ttl` if nothing is ever queued for it. `status.warmPoolSize` and `status.warmPoolHits` (and `lanternctl describe repo`) show how many are ready and how many jobs it has saved a cold start for.

## 3. Apply

```bash
lanternctl apply -f notetaker.yaml        # also: -f dir/ or -f - ; files in /etc/lantern/repos.d are applied at boot
lanternctl describe repo notetaker
```

`apply` stores the resource and runs preflight. Preflight runs again every 6h (`defaults.preflightInterval`), on demand with `lanternctl preflight NAME`, and whenever the spec changes.

## Onboarding from the web console

The console (`lanternctl ui url`, default `http://127.0.0.1:9480`) does steps 1–3 in a wizard. Sign in with the key from `lanternctl ui key`. From another machine, tunnel it: `ssh -L 9480:127.0.0.1:9480 HOST`.

1. **Link:** paste the repository URL and a fine-grained PAT. Nothing is stored yet: the console runs a dry-run preflight with the token held in memory (`POST /api/preview`).
2. **Verify:** the preflight conditions and findings. When you give no labels, the console suggests the self-hosted label set most of your jobs already use (for example `[self-hosted, lighthouse-ci]`), else `[self-hosted, lantern]`.
3. **Jobs:** every job, grouped by workflow. Lantern-compatible jobs are ticked. Jobs on GitHub-hosted runners show the one-line `runs-on` change that moves them; Lantern never writes to your repository. Deploy-looking jobs and jobs that need other runners can't be ticked. Choose what happens to jobs added later (`newJobs`, default auto).
4. **Review:** saving stores the token as credential `<name>-token` and applies the Repository with `spec.jobs`.

## Reading describe

`lanternctl describe repo NAME` has five sections: **Spec**, **Status**, **Conditions**, **Findings** (each with a `Fix:`), **Runners** and **Events**.

Phases:

| Phase | Meaning |
|---|---|
| `Pending` | accepted; preflight hasn't finished |
| `Blocked` | a blocking condition is `False`; nothing runs; the Findings say why and how to fix it |
| `Ready` | listener running, accepting jobs |
| `Degraded` | running, but the breaker is open or warnings need attention |
| `Suspended` | `spec.suspend: true` (or a `lantern down --drain` in progress) |

Conditions, in evaluation order:

| Condition | Checks | Typical failure → fix |
|---|---|---|
| `CredentialValid` | the token or App key works; expiry | `Unauthorized` → new token, `lanternctl creds set`; `ExpiresSoon` → rotate |
| `RepoAccessible` | the repository exists and is visible to the credential | `RepoNotFound` (404: repo not selected on the token, or org approval pending); `RepoForbidden` (403: org policy) |
| `PermissionsSufficient` | Administration:write, Actions:read, Contents:read | `MissingPermission` names the exact permission (from GitHub's `X-Accepted-GitHub-Permissions`) |
| `ActionsPolicyOK` | Actions enabled, repo-level self-hosted runners allowed, fork approval versus `forkPolicy` | `RunnersDisabledByPolicy` → an org owner allows repository runners; `ForkApprovalTooWeak` → require approval for all outside contributors |
| `WorkflowsCompatible` | actionlint plus a `runs-on` resolver for every job (matrix, `vars`, reusable workflows) | `UnservedLabel`: a job whose labels no runner has (it would queue for 24h) → add the label or `ignoreJobs`; `HostedLabel` (info): stays on GitHub |
| `RunnerRegistered` | scale set created, listener session live | usually transient; see the events |
| `CanaryPassed` | first job completed on Lantern (or the dispatched canary) | "no job assigned in 30m": check labels and whether anything was pushed |
| `Healthy` | breaker closed, no recent infrastructure failures | see [operations.md](operations.md#breaker-open-repository-degraded) |
| `Ready` | summary | |

## 4. Cutover and rollback

**Repositories already on self-hosted labels** (`runs-on: [self-hosted, foo]`): put the same labels in `spec.labels`. Jobs start landing on Lantern as soon as the repository is `Ready`. If the old fleet is still registered with the same labels, GitHub hands each job to whichever runner is free, which gives you a natural shadow period (see [migration.md](migration.md)).

**Repositories on GitHub-hosted runners** make one change per job:

```yaml
jobs:
  test:
    runs-on: ${{ fromJSON(vars.LANTERN_RUNNER || '["ubuntu-latest"]') }}
```

Merging this changes nothing while the variable is unset. Then:

```bash
lanternctl cutover notetaker    # sets LANTERN_RUNNER to the JSON array of spec.labels, e.g. ["self-hosted","lantern"]
lanternctl rollback notetaker   # deletes the variable; new jobs go back to ubuntu-latest
```

Both take effect for the next job that starts. Running jobs are not affected, and required-check names don't change because they come from job names. Cutover needs **Variables: Read and write**.

Keep in mind that GitHub-hosted images ship many preinstalled tools. The Lantern runner image is leaner (see `images/runner/README.md`), so jobs relying on preinstalled software may need a setup action (`actions/setup-node`, and so on). Cut over one repository at a time and watch the first runs.

## Offboarding

```bash
lanternctl rollback NAME          # if cut over
lanternctl delete repo NAME       # stops accepting jobs, lets running ones finish, removes the scale set
lanternctl cache purge NAME       # optional: free its caches now
lanternctl creds delete REF       # if nothing else uses it
```
