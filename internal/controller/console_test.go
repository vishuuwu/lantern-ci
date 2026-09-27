package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

func TestParseRepoURL(t *testing.T) {
	tests := []struct {
		in, repo, base string
		err            bool
	}{
		{in: "https://github.com/Acme/App", repo: "Acme/App", base: "https://github.com"},
		{in: "https://github.com/acme/app.git", repo: "acme/app", base: "https://github.com"},
		{in: "https://github.com/acme/app/tree/main/src", repo: "acme/app", base: "https://github.com"},
		{in: " github.com/acme/app/ ", repo: "acme/app", base: "https://github.com"},
		{in: "acme/app", repo: "acme/app", base: "https://github.com"},
		{in: "git@github.com:acme/app.git", repo: "acme/app", base: "https://github.com"},
		{in: "https://ghe.example.com/acme/app", repo: "acme/app", base: "https://ghe.example.com"},
		{in: "", err: true},
		{in: "acme", err: true},
		{in: "https://github.com/acme", err: true},
		{in: "ftp://github.com/acme/app", err: true},
		{in: "acme/-bad-", err: false, repo: "acme/-bad-", base: "https://github.com"},
		{in: "-acme/app", err: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			repo, base, err := ParseRepoURL(tt.in)
			if tt.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.repo, repo)
			require.Equal(t, tt.base, base)
		})
	}
}

func TestSuggestName(t *testing.T) {
	require.Equal(t, "lighthouseos", SuggestName("LighthouseOS"))
	require.Equal(t, "note-taker-2", SuggestName("note.taker_2"))
	require.Equal(t, "a-b", SuggestName("--a__b--"))
	require.Equal(t, "repo", SuggestName("..."))
	long := SuggestName("a-very-long-repository-name-that-goes-on-and-on-forever")
	require.LessOrEqual(t, len(long), v1alpha1.MaxNameLength)
	require.NoError(t, v1alpha1.ValidateName(long))
}

func TestPreviewNeverStoresTheToken(t *testing.T) {
	h := newHarness(t)
	h.pre.labels = []string{"self-hosted", "lighthouse-ci"}
	h.pre.jobs = []core.JobInfo{{Key: "ci.yml:tests", Workflow: "ci.yml", JobID: "tests", Class: v1alpha1.JobClassLantern}}
	before, _ := h.creds.List()

	res, err := h.ctl.Preview(bg, core.PreviewRequest{URL: "https://github.com/Acme/Big.Repo", Token: " github_pat_secret "})
	require.NoError(t, err)
	require.Equal(t, "Acme/Big.Repo", res.GitHub)
	require.Equal(t, "https://github.com", res.GitHubURL)
	require.Equal(t, "big-repo", res.SuggestedName)
	require.Equal(t, []string{"self-hosted", "lighthouse-ci"}, res.SuggestedLabels)
	require.Len(t, res.Jobs, 1)
	require.Len(t, res.Conditions, 5)
	require.NotNil(t, res.Findings)

	// The credential only lived in memory for the preflight run.
	require.Equal(t, "github_pat_secret", h.pre.lastCred.Token)
	require.Equal(t, "big-repo-token", h.pre.lastCred.Ref)
	require.Empty(t, h.pre.lastRepo.Spec.Labels, "labels are inferred when none are given")
	after, _ := h.creds.List()
	require.Equal(t, before, after)
	_, err = h.creds.Get("big-repo-token")
	require.Error(t, err)
	list, err := h.ctl.List(bg)
	require.NoError(t, err)
	require.Empty(t, list, "nothing stored")
	require.Zero(t, h.store.countEvents("Applied"))
}

func TestPreviewVariants(t *testing.T) {
	h := newHarness(t)

	res, err := h.ctl.Preview(bg, core.PreviewRequest{URL: "acme/app", CredentialRef: "tok", Labels: []string{"self-hosted", "gpu"}})
	require.NoError(t, err)
	require.Equal(t, "tok", h.pre.lastCred.Ref)
	require.Equal(t, "x", h.pre.lastCred.Token)
	require.Equal(t, []string{"self-hosted", "gpu"}, h.pre.lastRepo.Spec.Labels)
	require.Equal(t, []string{"self-hosted", "gpu"}, res.SuggestedLabels)
	require.NotNil(t, res.Jobs)

	// Preflight could not infer labels (e.g. workflows unreadable).
	res, err = h.ctl.Preview(bg, core.PreviewRequest{URL: "acme/app", CredentialRef: "tok"})
	require.NoError(t, err)
	require.Equal(t, []string{"self-hosted", "lantern"}, res.SuggestedLabels)

	for name, req := range map[string]core.PreviewRequest{
		"no credential":    {URL: "acme/app"},
		"both":             {URL: "acme/app", Token: "t", CredentialRef: "tok"},
		"bad url":          {URL: "nope", Token: "t"},
		"hosted label":     {URL: "acme/app", Token: "t", Labels: []string{"ubuntu-latest"}},
		"self-hosted only": {URL: "acme/app", Token: "t", Labels: []string{"self-hosted"}},
	} {
		_, err := h.ctl.Preview(bg, req)
		require.ErrorIs(t, err, core.ErrInvalid, name)
	}
	_, err = h.ctl.Preview(bg, core.PreviewRequest{URL: "acme/app", CredentialRef: "missing"})
	require.Error(t, err)
}

func TestSetRepoToken(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	h.apply(testRepo("web")) // shares credential "tok"
	solo := testRepo("solo")
	solo.Spec.CredentialRef = "solo-cred"
	h.creds.Set(core.Credential{Ref: "solo-cred", Type: "pat", Token: "old"})
	h.apply(solo)

	// A shared credential is not overwritten: the repo gets its own.
	got, err := h.ctl.SetRepoToken(bg, "app", " new-token ")
	require.NoError(t, err)
	require.Equal(t, "app-token", got.Spec.CredentialRef)
	c, err := h.creds.Get("app-token")
	require.NoError(t, err)
	require.Equal(t, "new-token", c.Token)
	shared, _ := h.creds.Get("tok")
	require.Equal(t, "x", shared.Token, "web's credential is untouched")
	require.NotNil(t, got.Status.LastPreflight, "preflight re-ran")

	// A credential used by this repository only is replaced in place.
	got, err = h.ctl.SetRepoToken(bg, "solo", "newer")
	require.NoError(t, err)
	require.Equal(t, "solo-cred", got.Spec.CredentialRef)
	c, _ = h.creds.Get("solo-cred")
	require.Equal(t, "newer", c.Token)

	_, err = h.ctl.SetRepoToken(bg, "app", "  ")
	require.ErrorIs(t, err, core.ErrInvalid)
	_, err = h.ctl.SetRepoToken(bg, "missing", "t")
	require.ErrorIs(t, err, core.ErrNotFound)
}

func TestSuspendResume(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	got, err := h.ctl.Suspend(bg, "app")
	require.NoError(t, err)
	require.True(t, got.Spec.Suspend)
	require.Equal(t, int64(2), got.Metadata.Generation)
	got, err = h.ctl.Suspend(bg, "app")
	require.NoError(t, err)
	require.Equal(t, int64(2), got.Metadata.Generation, "idempotent")
	got, err = h.ctl.Resume(bg, "app")
	require.NoError(t, err)
	require.False(t, got.Spec.Suspend)
	_, err = h.ctl.Suspend(bg, "missing")
	require.ErrorIs(t, err, core.ErrNotFound)
}

func TestRepoRunnersNewestFirstWithFinished(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	h.apply(testRepo("web"))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"r1", "r2", "r3"} {
		require.NoError(t, h.store.PutRunner(bg, core.RunnerRecord{ID: id, RepoName: "app", State: "busy", CreatedAt: base.Add(time.Duration(i) * time.Minute)}))
	}
	require.NoError(t, h.store.PutRunner(bg, core.RunnerRecord{ID: "w1", RepoName: "web", CreatedAt: base}))
	require.NoError(t, h.store.FinishRunner(bg, "r1", core.ExitInfo{ID: "r1", ExitCode: 0}))

	got, err := h.ctl.RepoRunners(bg, "app", 0)
	require.NoError(t, err)
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	require.Equal(t, []string{"r3", "r2", "r1"}, ids)

	got, err = h.ctl.RepoRunners(bg, "app", 2)
	require.NoError(t, err)
	require.Len(t, got, 2)
	_, err = h.ctl.RepoRunners(bg, "missing", 2)
	require.ErrorIs(t, err, core.ErrNotFound)
}

func TestStatusReportsConsoleURL(t *testing.T) {
	h := newHarness(t)
	h.ctl.set.ConsoleURL = "http://127.0.0.1:9480"
	st, err := h.ctl.Status(bg)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:9480", st.ConsoleURL)
}
