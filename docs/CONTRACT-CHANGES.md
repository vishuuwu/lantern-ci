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
