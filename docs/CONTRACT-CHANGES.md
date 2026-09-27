# Contract changes

Additive changes to the frozen contracts (`api/v1alpha1`, `internal/config/config.go`, `internal/core/core.go`). Append one entry per change: what changed, who needs it, and why.

## core.HostFacts.DataDirBytes (int64)
- **Added by:** config/hostinfo workstream.
- **Why:** `cache.maxTotalBytes` defaults to 50% of the data volume. `config.Resolve` only sees `HostFacts`, so it needs the volume size. `hostinfo` fills it from statfs of the data dir; 0 means unknown, and then no global cache cap is derived (with a warning).


## core.ErrConflict, core.ErrInvalid (error sentinels)
- **Added by:** control-plane (api/store/lanternctl) workstream.
- **Why:** the API server must map `core.Control` errors to HTTP statuses. `ErrNotFound` → 404 already existed; wrap `ErrInvalid` (or return a `*v1alpha1.ValidationError`) for 400, and `ErrConflict` for 409. Anything else is 500.

## api/v1alpha1 helpers (new files, no type changes)
- **Added by:** control-plane workstream.
- `Default(*Repository, Defaults)`, `Validate(Repository) error` (returns `*ValidationError` with k8s-style field paths), `ValidateName`, `ValidateGitHubRepo`, `ValidateCredentialRef`, `IsGitHubHostedLabel`, `ParseBytes("40Gi")`, `SetCondition/FindCondition/IsTrue`, `CRD() []byte`, and the `Default*` constants.
- **Why:** the controller defaults and validates on apply; preflight can reuse `IsGitHubHostedLabel`; lanternctl prints the CRD.

## Optional capabilities the controller discovers by type assertion (no core change)
- **Added by:** controller workstream.
- `Admitter` may implement `Readopt(core.Ticket) core.Ticket` (internal/admission does). At boot the controller readopts one ticket per adopted runner, with `ID` = runner ID and `Memory` = the stored `RunnerRecord.TicketMem` (or the profile's reserve), and later releases the returned ticket exactly once. Without it, adopted runners are not counted against the budget (a warning is logged).
- `CacheStore` may implement `Reclaim(activeLeaseIDs []string) error` (internal/cache does). The controller calls it **once per boot, always** (possibly with an empty list), after `Executor.List`, naming the leases of adopted runners. Adopted leases are released via `Release(&core.Lease{ID, RepoName}, healthy)` without `Path`.
- **Why:** re-adoption after a daemon restart must restore admission and lease accounting without widening the frozen interfaces.

## Controller owns Executor.Run
- **Added by:** controller workstream.
- `controller.(*Controller).Run` calls `Executor.Run` itself (adoption via `Executor.List` must happen before exits are consumed). lanternd must **not** call `Executor.Run`; it only constructs the executor and passes it in `controller.Deps`.
- `controller.Apply` returns errors wrapping `core.ErrInvalid` around a `*v1alpha1.ValidationError`; "being deleted" clashes wrap `core.ErrConflict`; missing repositories wrap `core.ErrNotFound`.
