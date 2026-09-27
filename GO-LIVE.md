# Go-live checklist

Everything that needs a human (root, GitHub admin, or a judgement call) is collected here, in order. Every other part of Lantern is built and tested. The generic procedure is in `docs/install.md` and `docs/onboarding.md`. The appendix in `docs/migration.md` covers retiring this host's legacy fleets.

**Status at hand-off**
- Unit tests pass with `-race` across every package.
- The e2e suite passes against real docker with a fake GitHub (5 scenarios).
- Preflight was run against real GitHub with a bad token and reported it correctly.

## 1. Docker live-restore (root, once)
Installing sysbox restarts dockerd. Without live-restore, that restart kills every container on the host, prod included.

```bash
sudo deploy/scripts/enable-live-restore.sh   # reloads dockerd config; no container restarts
```

## 2. Install (root)
```bash
rm -rf dist && make dist \
  && rm -rf /tmp/lantern && tar xzf dist/lantern-*.tar.gz -C /tmp \
  && cd /tmp/lantern                           # or copy the tarball to any server
sudo ./lantern.sh doctor                      # read-only; fix any FAIL
sudo ./lantern.sh install --with-volume 180Gi --with-sysbox --with-mirror --with-firewall
sudo lantern up && lantern status
```

What the install flags do:
- **`--with-volume`:** creates the fenced XFS data volume, so per-job quotas turn on and CI can never fill `/`.
- **`--with-sysbox`:** gives unprivileged docker-in-docker. It refuses to run unless live-restore is on (or you pass `--allow-docker-restart`).
- **`--with-mirror`:** starts a registry pull-through cache.
- **`--with-firewall`:** job containers can't reach LAN or host services.

Every step is idempotent. `--dry-run` prints the actions without running them. Afterwards, back up `/etc/lantern` (it holds the credentials key) and add operators to the `lantern` group.

## 3. Open the console (you)
```bash
lanternctl ui key                                   # prints the console API key
ssh -L 9480:localhost:9480 fastcode-nuc             # from your laptop; or browse on the server
```
Open http://localhost:9480 and paste the key. Onboarding (steps 4–5) can be done entirely in the console: **Add repository** takes the repo link and a token. The page shows exactly how to create the token on GitHub, verifies it, lists every CI job so you can choose what runs here, and saves. The CLI commands below do the same thing.

## 3b. GitHub credential (you, CLI alternative)
Pick one:

- **GitHub App** (recommended). Repository permissions:
  - Administration: RW
  - Actions: R, or RW for the dispatch canary
  - Contents: R
  - Metadata: R
  - Variables: RW, for cutover

  Install it on the repos, then:
  ```bash
  lanternctl creds set gh-app --app-client-id … --installation-id … --private-key-file app.pem
  ```
- **Fine-grained PAT** with the same permissions:
  ```bash
  lanternctl creds set notetaker-pat --pat-stdin
  ```

## 4. Onboard, one repo at a time (you)
```bash
lanternctl init repo notetaker --github stencilman/lighthouse-notetaker --credential gh-app --labels self-hosted,billy-ci > notetaker.yaml
lanternctl apply -f notetaker.yaml
lanternctl describe repo notetaker            # each failed check prints its fix
```

- **Order:** notetaker (its old fleet is already stopped) → Billy (`[self-hosted, lighthouse-ci]`) → lighthouseOS.
- **Workflow YAML changes:** none. Lantern registers the labels the workflows already use.
- **Two runner pools on one label:** while an old fleet still serves the same label, both pools take jobs. That is the shadow period.

Preflight already flags two existing problems in your repos:
- **Billy and lighthouseOS `deploy-staging`** wants a label no runner has, so the job queues for 24h. Give it a deploy runner, or list it in `spec.ignoreJobs` if it is meant to run elsewhere.
- **`merge-gate` and Billy's `onboarding-tui-tests`** stay on GitHub-hosted runners (`ubuntu-latest`). That is fine as is.

## 5. Retire the legacy fleets (root)
Once each repo has been Ready with green jobs for a day, follow `docs/migration.md` → *Appendix: legacy fleets on fastcode-nuc*. Then raise `resources.memoryBudget` toward 10Gi. The auto value is 6.6Gi, because billybot reserves 11.6Gi.

## Decisions still open
| Decision | Default chosen | Change it in |
|---|---|---|
| Kubernetes | kubectl-style CLI with a CRD-compatible schema (`lanternctl crd` prints a real CRD) | ADR-009 |
| CI memory budget | auto: 6.6Gi on this host | `resources.memoryBudget` |
| Reserved cores | 0–3 kept for prod; CI uses 4–15 | `resources.cpus` / `reservedCPUs` |
| Fork PRs | `forkPolicy: deny` | per-repo `spec.forkPolicy` |
