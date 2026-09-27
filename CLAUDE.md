# Lantern: notes for Claude

Lantern is a generic self-hosted GitHub Actions runner service: an autoscaler built on `actions/scaleset` that starts ephemeral JIT runner containers under cgroup, disk and admission fences on a shared host.
- **Why it exists:** `PLAN.md`.
- **Decisions:** `DECISIONS.md` (ADRs). Append new ones; never edit accepted ones.
- **Implementer rules:** `SPEC.md`.
- **Human-only steps:** `GO-LIVE.md`.

## Toolchain
- Go 1.27 lives in `~/.local/go/bin`. Run `export PATH=$HOME/.local/go/bin:$PATH` first.
- `make test`: unit tests, `-race`.
- `make e2e`: real docker plus a fake GitHub, about 2–3 min. Everything it creates is labelled `dev.lantern.test=1` and removed.
- `make lint`: go vet plus shellcheck. shellcheck is in `~/.local/bin`.
- **Never run `go mod tidy`.** `internal/tools/deps.go` pins dependencies.

## Layout
- **`internal/core/core.go`:** all cross-package interfaces, plus which package owns each one. Contract changes must be additive and logged in `docs/CONTRACT-CHANGES.md`.
- **`cmd/lanternd`:** wiring. Each component registers its own Prometheus collectors; `serve_test.go` guards against duplicate registration.
- **`cmd/lanternctl`:** kubectl-style CLI.
- **`internal/console`:** the localhost web console (API-key sign-in). `web/` is plain ES modules with no build step. The approved design and brand are in `docs/console/design-v4.html` and `design.md`, and the API contract is in `docs/console/CONTRACT.md`. Run `go run -tags devserver ./internal/console/devserver` for a mock backend.
- **`api/v1alpha1`:** the `Repository` resource (CRD-compatible).
- **`internal/controller`:** reconcilers, the scaler pump, and exit handling. Record breaker outcomes *before* anything wakes the pump.
- **`images/runner`:** the job image and its entrypoint phase and exit-code protocol (see SPEC.md).
- **Deployment:** `lantern.sh` + `deploy/`, driven by `lanternd config resolve --json`. That JSON's field names are a contract with `deploy/scripts/render.sh`.

## This host (fastcode-nuc) is shared production
- **Never do these here:** sudo, stopping or restarting services, `docker system prune`, or touching containers outside the `dev.lantern.*` labels.
- **No live fixes, ever.** Don't repair a deployed host by hand, not even Lantern's own resources. Fix the installer or the daemon so that `lantern.sh install`/`upgrade` converges the host, commit, run `make dist`, and give the user the command. Every server must be reproducible from the repo.
- **Legacy CI fleets are still live:** `lhos-ci-runner@*` and `billy-ci-runner@*`. Retire them only via `docs/migration.md`.
- **Lantern is not installed yet.** The install needs root; that is step 2 in GO-LIVE.md.
- **Memory:** billybot reserves 11.6Gi through MemoryMin, so the auto CI memory budget is 6.6Gi.
- **Isolation:** sysbox isn't installed, so the runtime falls back to privileged dind.
- **Still unverified against real GitHub:** the scale-set registration and label matching for `[self-hosted, <label>]`. This needs a real token or App.

## Style
Match the surrounding code: `log/slog`, errors wrapped with `%w`, table-driven tests with testify, and hermetic fakes. Any bug fix gets a test that would have caught it.
