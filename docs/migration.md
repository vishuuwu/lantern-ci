# Migrating to Lantern

The migration pattern is the same whatever you migrate from:

1. **Shadow.** Lantern serves the repository alongside the old runners.
2. **Cut over.** Only Lantern serves it.
3. **Retire** the old runners.

Rollback is possible at every step and takes effect for the next job.

## Before you start

1. `lantern doctor` on the target host.

   The "Existing CI runners" section lists every GitHub runner process (`Runner.Listener`), grouped by container or systemd unit, plus runner-like units. It also shows how much memory their limits commit.

2. **Budget memory for both fleets during the shadow period.**

   The old fleet's caps and Lantern's `memoryBudget` must fit together on the host. Shrink the old fleet first (fewer slots) rather than overcommitting: overcommit is the classic cause of host stalls.

3. **List the jobs that must not move.**

   Deploy jobs that mutate the host (the host docker socket, `git pull` in `/opt`, `docker compose up` on production) stay on their dedicated runners. Put them in `spec.ignoreJobs`, so preflight reports them as "served elsewhere" rather than as a problem.

4. **Create the credential** and the Repository YAML ([onboarding.md](onboarding.md)).

## From an existing self-hosted fleet

The old runners and Lantern can register **the same labels**. GitHub gives each job to any idle runner that matches, so both fleets serve jobs during the shadow period, and no workflow file changes at any point.

1. **Shadow (a day or more).**

   Set `spec.labels` to exactly the labels the workflows use (for example `[self-hosted, billy-ci]`), then apply:

   ```bash
   lanternctl apply -f repo.yaml
   lanternctl describe repo NAME
   ```

   Wait for `Ready`. Check `WorkflowsCompatible`: every job should land on Lantern or be in `ignoreJobs`. Watch the jobs that land on Lantern:

   - `lanternctl runners NAME`
   - the `lnt-*` runners in the repository's Settings → Actions → Runners
   - the job logs on GitHub: the runner name starts with `lnt-`

   Compare duration and flakiness with the old fleet. Caches warm up after the first few runs.

2. **Cut over.**

   Stop the old fleet's runners for this repository. They must *deregister* (ephemeral runners do so after their job). Otherwise they show as offline, which is harmless but noisy. From then on, only Lantern takes the jobs.

3. **Roll back if needed.**

   Start the old runners again. They pick up jobs immediately. To take Lantern out entirely:

   ```bash
   lanternctl apply -f repo.yaml   # after setting spec.suspend: true
   # or
   lanternctl delete repo NAME
   ```

4. **Retire.** After a quiet period (a week is typical):

   - disable and remove the old units, containers, volumes and images;
   - delete leftover offline runner registrations;
   - give their memory to Lantern (`resources.memoryBudget`, then `lantern install && lantern restart`).

## From GitHub-hosted runners

1. **Prepare.**

   Apply the Repository with the default labels (`[self-hosted, lantern]`) and wait for `Ready`. `WorkflowsCompatible` lists every job as `HostedLabel` (info) for now.

2. **Make it switchable.**

   Open one PR that changes each job to use the toggle:

   ```yaml
   runs-on: ${{ fromJSON(vars.LANTERN_RUNNER || '["ubuntu-latest"]') }}
   ```

   With the variable unset, nothing changes.

3. **Shadow (optional).**

   Point a single low-risk job at `[self-hosted, lantern]` directly, or use a `dispatch` canary (`spec.canary`), to compare speed and behaviour.

4. **Cut over.**

   ```bash
   lanternctl cutover NAME
   ```

   This sets the variable, and every job's next run lands on Lantern. Check tool differences: GitHub-hosted images ship many preinstalled tools, so add setup actions where a job assumed one.

5. **Roll back.**

   ```bash
   lanternctl rollback NAME
   ```

   This deletes the variable, and new runs go back to GitHub-hosted runners.

## Order of migration

Move one repository at a time:

1. Start with the one whose old fleet is already stopped or cheapest to lose.
2. Then the busiest.
3. Last, the one with the most special cases.

Keep each in shadow at least a day.

---

## Appendix: legacy fleets on fastcode-nuc

This appendix only describes the legacy fleets and the steps to retire them. Run nothing here until each repository has been cut over and has run cleanly on Lantern. Execute it as root, during a quiet period, one fleet at a time.

### What exists

| Fleet | Units | Serves | Mechanism |
|---|---|---|---|
| lhos-ci | `lhos-ci-runner@1..4.service` (template `/etc/systemd/system/lhos-ci-runner@.service`) | lighthouseOS, Billy | `/opt/lhos-ci/ephemeral-runner.sh <slot>` starts a runner container plus a privileged dind container per slot (`lhos-ci-runner-s<N>-*`, `lhos-ci-dind-s<N>-*`); config in `/etc/lhos-ci/runner.env`; `ExecStopPost=/opt/lhos-ci/reap-orphans.sh` |
| billy-ci | `billy-ci-runner@1..5.service` (template `/etc/systemd/system/billy-ci-runner@.service` + drop-in `50-host.conf`) | lighthouse-notetaker | `/opt/billy-ci/supervisor.sh <slot>` runs one job per fresh container pair; `ExecStopPost=/opt/billy-ci/reap.sh`; `RuntimeDirectory=billy-ci` |

At the time of writing, doctor reported `lhos-ci-runner@1,2` active, `@3,4` failed, all `billy-ci-runner@1..5` stopped, and 5 GiB memory limits on each running lhos runner container.

Both fleets carry **deploy labels** (for example `lighthouse-staging` and Billy's deploy labels). Those jobs are out of scope for Lantern (ADR-010). Before retiring a fleet, confirm that its deploy jobs are served by their dedicated deploy runners, or keep one slot for them.

### Retire a fleet with one command

`deploy/scripts/retire-runner-fleet.sh` automates the manual steps below for any fleet named by a prefix:
- It refuses while a runner is mid-job.
- It backs up units, drop-ins, `/opt/NAME` and `/etc/NAME` to `/var/backups/lantern-retired/`.
- It stops and disables the fleet's timers and services, removes its containers, networks, volumes and images (only names starting with `NAME-`) and its unit files, and prints the restore command.

```bash
sudo /usr/local/lib/lantern/deploy/scripts/retire-runner-fleet.sh --dry-run lhos-ci billy-ci   # review
sudo /usr/local/lib/lantern/deploy/scripts/retire-runner-fleet.sh lhos-ci billy-ci
```

### Retirement steps (per fleet; lhos-ci shown, billy-ci is identical with its own names)

1. **Confirm the replacement.**

   Check both of these:

   - `lanternctl describe repo <each repo the fleet served>` shows `Ready`, with a passed canary and recent successful jobs.
   - No workflow still needs a label that only this fleet provides. `WorkflowsCompatible` shows `UnservedLabel` for any such job.

2. **Stop taking new jobs, and let running ones finish.**

   ```bash
   systemctl stop 'lhos-ci-runner@*.service'
   ```

   `KillMode=mixed` plus the supervisor's trap wait for the current job; billy-ci waits up to its `TimeoutStopSec` (65 min). Then:

   ```bash
   systemctl disable 'lhos-ci-runner@*.service'
   systemctl list-units 'lhos-ci-runner@*'   # all inactive
   ```

3. **Remove the leftover containers and volumes.**

   The `ExecStopPost` reapers already remove them. Verify, and remove stragglers by the fleet's own name prefix only (never a global prune: this host runs production):

   ```bash
   docker ps -a --filter name=lhos-ci- --format '{{.Names}}'
   docker volume ls --filter name=lhos-ci --format '{{.Name}}'
   ```

4. **Delete the offline runner registrations on GitHub.**

   For each repository, list them and delete the ones that belonged to the fleet:

   ```bash
   gh api repos/OWNER/REPO/actions/runners --paginate -q '.runners[] | [.id,.name,.status] | @tsv'
   gh api -X DELETE repos/OWNER/REPO/actions/runners/<id>
   ```

   Ephemeral runners normally deregister themselves, so this is only cleanup. Lantern's own runners are named `lnt-*`; don't delete those.

5. **Remove the units and files** (after keeping a backup):

   ```bash
   tar czf /root/lhos-ci-retired-$(date +%F).tgz /etc/systemd/system/lhos-ci-runner@.service* /opt/lhos-ci /etc/lhos-ci
   rm -rf /etc/systemd/system/lhos-ci-runner@.service /etc/systemd/system/lhos-ci-runner@.service.d
   systemctl daemon-reload && systemctl reset-failed
   ```

   For billy-ci, also remove `/etc/systemd/system/billy-ci-runner@.service.d/50-host.conf`; `/run/billy-ci` disappears on the next reboot. Remove `/opt/lhos-ci` and `/etc/lhos-ci` only after a quiet week. Remove any fleet-specific prune timers or cron jobs that existed only for this fleet.

6. **Reclaim the memory.**

   With both fleets gone, raise `resources.memoryBudget` in `/etc/lantern/lantern.yaml` toward the plan's 10Gi (MemoryMax 12Gi), check `lantern doctor`, then:

   ```bash
   lantern install && lantern restart
   ```

   Running jobs are not affected.

7. **Rollback, if needed within the quiet period:**

   ```bash
   tar xzf /root/lhos-ci-retired-*.tgz -C /
   systemctl daemon-reload
   systemctl enable --now 'lhos-ci-runner@1' 'lhos-ci-runner@2'
   ```

   Lower Lantern's budget first so both fleets fit in memory.
