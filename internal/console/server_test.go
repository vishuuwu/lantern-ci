package console

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/api/wire"
	"github.com/fastcode/lantern/internal/core"
)

var testAssets = fstest.MapFS{
	"index.html":        {Data: []byte("<!doctype html><title>Lantern</title><script type=module src=/app.js></script>")},
	"app.js":            {Data: []byte("export const x = 1;\n")},
	"app.css":           {Data: []byte("body{}")},
	"views/overview.js": {Data: []byte("export default {};\n")},
}

type env struct {
	t    *testing.T
	fake *fakeControl
	keys *KeyStore
	srv  *Server

	mu  sync.Mutex
	now time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	keys, err := OpenKeyStore(t.TempDir()+"/console.key", KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	e := &env{t: t, fake: newFakeControl(), keys: keys, now: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
	e.srv, err = New(Options{Control: e.fake, Keys: keys, Assets: testAssets, Now: e.clock})
	require.NoError(t, err)
	return e
}

func (e *env) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = e.now.Add(d)
}

type reqOpt func(*http.Request)

func csrf(r *http.Request) { r.Header.Set(CSRFHeader, "1") }
func bearer(key string) reqOpt {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
}
func cookie(c *http.Cookie) reqOpt                 { return func(r *http.Request) { r.AddCookie(c) } }
func header(k, v string) reqOpt                    { return func(r *http.Request) { r.Header.Set(k, v) } }
func (e *env) authed() []reqOpt                    { return []reqOpt{bearer(e.keys.Key()), csrf} }
func (e *env) authedGet() []reqOpt                 { return []reqOpt{bearer(e.keys.Key())} }
func withOpts(o []reqOpt, more ...reqOpt) []reqOpt { return append(append([]reqOpt{}, o...), more...) }

func (e *env) do(method, path, body string, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for _, o := range opts {
		o(req)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var we wire.Error
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &we), rec.Body.String())
	require.NotEmpty(t, we.Error)
	return we.Code
}

func (e *env) signIn(remember bool) *http.Cookie {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"key": e.keys.Key(), "remember": remember})
	rec := e.do(http.MethodPost, "/api/session", string(body), csrf)
	require.Equal(e.t, http.StatusNoContent, rec.Code, rec.Body.String())
	cs := rec.Result().Cookies()
	require.Len(e.t, cs, 1)
	return cs[0]
}

func TestSignInSetsAStrictHttpOnlyCookie(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(false)
	require.Equal(t, SessionCookie, c.Name)
	require.True(t, c.HttpOnly)
	require.Equal(t, http.SameSiteStrictMode, c.SameSite)
	require.Equal(t, "/", c.Path)
	require.False(t, c.Secure, "plain HTTP on localhost")
	require.Zero(t, c.MaxAge, "browser-session cookie without remember")
	require.True(t, c.Expires.IsZero())
	require.NotContains(t, c.Value, e.keys.Key(), "the cookie never carries the key")

	remembered := e.signIn(true)
	require.Equal(t, int((7 * 24 * time.Hour).Seconds()), remembered.MaxAge)

	rec := e.do(http.MethodGet, "/api/status", "", cookie(c))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"consoleURL":"http://127.0.0.1:9480"`)
	require.Contains(t, rec.Body.String(), `"memoryBudget":6442450944`, "lowerCamel JSON")
	require.Equal(t, http.StatusNoContent, e.do(http.MethodGet, "/api/session", "", cookie(c)).Code)

	// Sign out clears the cookie.
	rec = e.do(http.MethodDelete, "/api/session", "", cookie(c), csrf)
	require.Equal(t, http.StatusNoContent, rec.Code)
	out := rec.Result().Cookies()
	require.Len(t, out, 1)
	require.Equal(t, -1, out[0].MaxAge)
}

func TestSignInRejectsBadKeysAndMissingCSRF(t *testing.T) {
	e := newEnv(t)
	rec := e.do(http.MethodPost, "/api/session", `{"key":"lk_wrong"}`, csrf)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, CodeBadKey, errCode(t, rec))
	require.Empty(t, rec.Result().Cookies())

	rec = e.do(http.MethodPost, "/api/session", `{"key":"`+e.keys.Key()+`"}`)
	require.Equal(t, http.StatusForbidden, rec.Code, "sign-in is a mutation too")
	require.Equal(t, CodeCSRF, errCode(t, rec))

	rec = e.do(http.MethodPost, "/api/session", `{"key":`, csrf)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestUnauthenticatedRequestsGet401(t *testing.T) {
	e := newEnv(t)
	good := e.signIn(true)
	tampered := *good
	tampered.Value = strings.Replace(good.Value, ".", "0.", 1)
	forged := &http.Cookie{Name: SessionCookie, Value: signSession("lk_not-the-key", e.clock().Add(time.Hour))}

	for _, path := range []string{"/api/status", "/api/repositories", "/api/repositories/app", "/api/runners", "/api/events", "/api/credentials", "/api/repositories/app/runners"} {
		for name, opts := range map[string][]reqOpt{
			"none":         nil,
			"tampered":     {cookie(&tampered)},
			"forged":       {cookie(forged)},
			"wrong bearer": {bearer("lk_nope")},
			"basic auth":   {header("Authorization", "Basic "+e.keys.Key())},
			// A wrong Authorization header is not rescued by a good cookie.
			"bad bearer with good cookie": {bearer("lk_nope"), cookie(good)},
		} {
			rec := e.do(http.MethodGet, path, "", opts...)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s", name, path)
			require.Equal(t, CodeUnauthorized, errCode(t, rec))
		}
	}
	rec := e.do(http.MethodPost, "/api/preview", `{}`, csrf)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	// Sessions expire.
	require.Equal(t, http.StatusOK, e.do(http.MethodGet, "/api/status", "", cookie(good)).Code)
	e.advance(DefaultSessionTTL)
	require.Equal(t, http.StatusUnauthorized, e.do(http.MethodGet, "/api/status", "", cookie(good)).Code)
}

func TestBearerAuth(t *testing.T) {
	e := newEnv(t)
	rec := e.do(http.MethodGet, "/api/repositories", "", e.authedGet()...)
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `[]`, rec.Body.String())
}

func TestMutationsRequireTheCSRFHeader(t *testing.T) {
	e := newEnv(t)
	c := e.signIn(false)
	_, err := e.fake.Apply(context.Background(), v1alpha1.Repository{Metadata: v1alpha1.ObjectMeta{Name: "app"}, Spec: v1alpha1.RepositorySpec{GitHub: "acme/app", CredentialRef: "c"}})
	require.NoError(t, err)
	for _, m := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/preview", `{"url":"acme/app","token":"t"}`},
		{http.MethodPost, "/api/repositories", `{}`},
		{http.MethodPatch, "/api/repositories/app/jobs", `{}`},
		{http.MethodPut, "/api/repositories/app/token", `{"token":"t"}`},
		{http.MethodPost, "/api/repositories/app/preflight", ``},
		{http.MethodPost, "/api/repositories/app/suspend", ``},
		{http.MethodPost, "/api/repositories/app/resume", ``},
		{http.MethodPost, "/api/repositories/app/cache/purge", ``},
		{http.MethodDelete, "/api/repositories/app", ``},
		{http.MethodDelete, "/api/session", ``},
	} {
		for name, opts := range map[string][]reqOpt{"cookie": {cookie(c)}, "bearer": e.authedGet(), "wrong value": {cookie(c), header(CSRFHeader, "yes")}} {
			rec := e.do(m.method, m.path, m.body, opts...)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s %s (%s)", m.method, m.path, name)
			require.Equal(t, CodeCSRF, errCode(t, rec))
		}
	}
	require.Empty(t, e.fake.previews, "nothing ran")
	_, err = e.fake.Get(context.Background(), "app")
	require.NoError(t, err, "not deleted")
	require.Equal(t, http.StatusOK, e.do(http.MethodPost, "/api/repositories/app/suspend", "", cookie(c), csrf).Code)
}

func TestRotatingTheKeyInvalidatesSessions(t *testing.T) {
	e := newEnv(t)
	old := e.keys.Key()
	c := e.signIn(true)
	require.Equal(t, http.StatusOK, e.do(http.MethodGet, "/api/status", "", cookie(c)).Code)

	fresh, err := e.keys.Rotate()
	require.NoError(t, err)
	require.NotEqual(t, old, fresh)
	require.Equal(t, http.StatusUnauthorized, e.do(http.MethodGet, "/api/status", "", cookie(c)).Code)
	require.Equal(t, http.StatusUnauthorized, e.do(http.MethodGet, "/api/status", "", bearer(old)).Code)
	rec := e.do(http.MethodPost, "/api/session", `{"key":"`+old+`"}`, csrf)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, http.StatusOK, e.do(http.MethodGet, "/api/status", "", bearer(fresh)).Code)
	c2 := e.signIn(false)
	require.Equal(t, http.StatusOK, e.do(http.MethodGet, "/api/status", "", cookie(c2)).Code)
}

func TestSignInIsRateLimited(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < DefaultLoginRate; i++ {
		rec := e.do(http.MethodPost, "/api/session", `{"key":"guess"}`, csrf)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "attempt %d", i+1)
	}
	body := `{"key":"` + e.keys.Key() + `"}`
	rec := e.do(http.MethodPost, "/api/session", body, csrf)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "even the right key waits")
	require.Equal(t, CodeRateLimited, errCode(t, rec))
	require.NotEmpty(t, rec.Header().Get("Retry-After"))

	e.advance(time.Minute)
	require.Equal(t, http.StatusNoContent, e.do(http.MethodPost, "/api/session", body, csrf).Code)
}

func TestPreviewPassesTheTokenThroughWithoutStoringIt(t *testing.T) {
	e := newEnv(t)
	const secret = "github_pat_11SECRETSECRET"
	rec := e.do(http.MethodPost, "/api/preview", `{"url":"https://github.com/acme/billy","token":"`+secret+`","labels":[]}`, e.authed()...)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), secret, "the token is never echoed")
	require.Len(t, e.fake.previews, 1)
	require.Equal(t, secret, e.fake.previews[0].Token)
	require.Equal(t, "https://github.com/acme/billy", e.fake.previews[0].URL)
	creds, _ := e.fake.ListCredentials(context.Background())
	require.Empty(t, creds, "preview stores no credential")
	require.Empty(t, e.fake.repos, "preview stores no repository")

	var got map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	for _, k := range []string{"github", "suggestedName", "suggestedLabels", "repo", "token", "conditions", "findings", "jobs"} {
		require.Contains(t, got, k)
	}
	require.Equal(t, "acme/billy", got["repo"].(map[string]any)["fullName"])
	require.Equal(t, "fine-grained-pat", got["token"].(map[string]any)["kind"])
	job := got["jobs"].([]any)[1].(map[string]any)
	require.Equal(t, "hosted", job["class"])
	require.Contains(t, job["snippet"], "vars.LANTERN_RUNNER")

	rec = e.do(http.MethodPost, "/api/preview", `{"token":"x"}`, e.authed()...)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, wire.CodeInvalid, errCode(t, rec))
}

func TestCreateRepository(t *testing.T) {
	e := newEnv(t)
	const secret = "github_pat_CREATE"
	body := `{"repository":{"metadata":{"name":"billy"},"spec":{"github":"acme/billy","labels":["self-hosted","lighthouse-ci"],
		"jobs":{"newJobs":"auto","run":["v2-verify.yml:verify"],"known":["v2-verify.yml:verify","ci.yml:lint"]}}},"token":"` + secret + `"}`
	rec := e.do(http.MethodPost, "/api/repositories", body, e.authed()...)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), secret)
	var resp wire.ApplyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, wire.ApplyCreated, resp.Result)
	require.Equal(t, "billy-token", resp.Repository.Spec.CredentialRef)
	require.Equal(t, []string{"v2-verify.yml:verify"}, resp.Repository.Spec.Jobs.Run)
	require.Equal(t, core.Credential{Ref: "billy-token", Type: "pat", Token: secret}, e.fake.creds["billy-token"])

	// Same body again: unchanged. Without a token the stored ref stays.
	rec = e.do(http.MethodPost, "/api/repositories", body, e.authed()...)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, wire.ApplyUnchanged, resp.Result)

	noToken := `{"repository":{"metadata":{"name":"billy"},"spec":{"github":"acme/billy","credentialRef":"billy-token","labels":["self-hosted","lighthouse-ci"],"suspend":true}}}`
	rec = e.do(http.MethodPost, "/api/repositories", noToken, e.authed()...)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, wire.ApplyConfigured, resp.Result)

	// A failed create does not leave the new credential behind.
	bad := `{"repository":{"metadata":{"name":"broken"},"spec":{"github":"not a repo"}},"token":"t"}`
	rec = e.do(http.MethodPost, "/api/repositories", bad, e.authed()...)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.NotContains(t, e.fake.creds, "broken-token")

	rec = e.do(http.MethodPost, "/api/repositories", `{"repository":{"metadata":{"name":"Bad_Name"}}}`, e.authed()...)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = e.do(http.MethodPost, "/api/repositories", `{"repository":{"kind":"Pod","metadata":{"name":"x"}}}`, e.authed()...)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestRepoRunsRoute(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.fake.Apply(ctx, v1alpha1.Repository{Metadata: v1alpha1.ObjectMeta{Name: "app"}, Spec: v1alpha1.RepositorySpec{GitHub: "acme/app", CredentialRef: "app-token"}})
	require.NoError(t, err)
	now := e.clock()
	e.fake.runners = []core.RunnerRecord{
		{ID: "r1", RepoName: "app", State: "done", CreatedAt: now, JobName: "tests", WorkflowRef: "acme/app/.github/workflows/ci.yml@refs/pull/9/merge", WorkflowRunID: 100},
		{ID: "r2", RepoName: "app", State: "idle", CreatedAt: now.Add(-time.Minute)},                         // no job yet: no run id
		{ID: "r3", RepoName: "app", State: "busy", CreatedAt: now.Add(-2 * time.Minute), WorkflowRunID: 200}, // run id not resolved yet
	}
	e.fake.runs = map[int64]core.WorkflowRun{
		100: {RunID: 100, HeadSHA: "abcdef1234567890", HeadBranch: "fix", PRNumber: 9, PRTitle: "Fix the thing",
			PRURL: "https://github.com/acme/app/pull/9", Event: "pull_request", CommitMessage: "Fix the thing",
			HTMLURL: "https://github.com/acme/app/actions/runs/100", Status: "completed", Conclusion: "success"},
	}

	rec := e.do(http.MethodGet, "/api/repositories/app/runs", "", e.authedGet()...)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var tree RunsTree
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tree))
	require.Len(t, tree.Groups, 1)
	require.Equal(t, "pr", tree.Groups[0].Kind)
	require.Equal(t, 9, tree.Groups[0].PRNumber)
	require.Len(t, tree.Groups[0].Commits, 1)
	require.Equal(t, "ci.yml", tree.Groups[0].Commits[0].Runs[0].Workflow)
	require.Len(t, tree.Ungrouped, 2, "no job yet, and an unresolved run id, both fall back flat")

	require.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/api/repositories/nope/runs", "", e.authedGet()...).Code)
}

func TestRepositoryRoutes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.fake.Apply(ctx, v1alpha1.Repository{Metadata: v1alpha1.ObjectMeta{Name: "app"}, Spec: v1alpha1.RepositorySpec{GitHub: "acme/app", CredentialRef: "app-token"}})
	require.NoError(t, err)
	_, err = e.fake.Apply(ctx, v1alpha1.Repository{Metadata: v1alpha1.ObjectMeta{Name: "web"}, Spec: v1alpha1.RepositorySpec{GitHub: "acme/web", CredentialRef: "web-token"}})
	require.NoError(t, err)
	now := e.clock()
	e.fake.runners = []core.RunnerRecord{
		{ID: "r3", RepoName: "app", State: "busy", CreatedAt: now},
		{ID: "r2", RepoName: "app", State: "done", CreatedAt: now.Add(-time.Minute), FinishedAt: &now},
		{ID: "w1", RepoName: "web", State: "idle", CreatedAt: now.Add(-2 * time.Minute)},
	}
	e.fake.events = []core.Event{{RepoName: "app", Reason: "Applied"}, {RepoName: "web", Reason: "Applied"}}

	rec := e.do(http.MethodGet, "/api/repositories", "", e.authedGet()...)
	var repos []v1alpha1.Repository
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &repos))
	require.Len(t, repos, 2)
	require.Equal(t, "app", repos[0].Metadata.Name, "sorted by name")

	rec = e.do(http.MethodGet, "/api/repositories/missing", "", e.authedGet()...)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, wire.CodeNotFound, errCode(t, rec))

	rec = e.do(http.MethodPatch, "/api/repositories/app/jobs", `{"newJobs":"manual","run":["ci.yml:a"],"known":["ci.yml:a","ci.yml:b"]}`, e.authed()...)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var repo v1alpha1.Repository
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &repo))
	require.Equal(t, v1alpha1.NewJobsManual, repo.Spec.Jobs.NewJobs)
	rec = e.do(http.MethodPatch, "/api/repositories/app/jobs", `{"run":["bad key"]}`, e.authed()...)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	rec = e.do(http.MethodPut, "/api/repositories/app/token", `{"token":"github_pat_NEW"}`, e.authed()...)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), "github_pat_NEW")
	require.Equal(t, "github_pat_NEW", e.fake.creds["app-token"].Token)
	require.Contains(t, e.fake.calls, "preflight app")

	rec = e.do(http.MethodPost, "/api/repositories/app/suspend", "", e.authed()...)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &repo))
	require.True(t, repo.Spec.Suspend)
	rec = e.do(http.MethodPost, "/api/repositories/app/resume", "", e.authed()...)
	repo = v1alpha1.Repository{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &repo))
	require.False(t, repo.Spec.Suspend)
	require.Equal(t, http.StatusOK, e.do(http.MethodPost, "/api/repositories/app/preflight", "", e.authed()...).Code)
	require.Equal(t, http.StatusNoContent, e.do(http.MethodPost, "/api/repositories/app/cache/purge", "", e.authed()...).Code)

	rec = e.do(http.MethodGet, "/api/repositories/app/runners?limit=1", "", e.authedGet()...)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, e.fake.limit)
	rec = e.do(http.MethodGet, "/api/repositories/app/runners", "", e.authedGet()...)
	require.Equal(t, defaultLimit, e.fake.limit)
	var runners []core.RunnerRecord
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &runners))
	require.Len(t, runners, 2, "finished runners included")
	require.Equal(t, http.StatusBadRequest, e.do(http.MethodGet, "/api/repositories/app/runners?limit=0", "", e.authedGet()...).Code)
	require.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/api/repositories/nope/runners", "", e.authedGet()...).Code)

	rec = e.do(http.MethodGet, "/api/runners", "", e.authedGet()...)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &runners))
	require.Equal(t, []string{"r3", "w1"}, []string{runners[0].ID, runners[1].ID}, "active only, newest first")

	rec = e.do(http.MethodGet, "/api/events?limit=5000", "", e.authedGet()...)
	require.Equal(t, maxLimit, e.fake.limit)
	var evs []core.Event
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &evs))
	require.Len(t, evs, 2)
	rec = e.do(http.MethodGet, "/api/repositories/web/events", "", e.authedGet()...)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &evs))
	require.Len(t, evs, 1)

	rec = e.do(http.MethodGet, "/api/credentials", "", e.authedGet()...)
	require.JSONEq(t, `["app-token"]`, rec.Body.String())

	require.Equal(t, http.StatusNoContent, e.do(http.MethodDelete, "/api/repositories/web", "", e.authed()...).Code)
	require.Equal(t, http.StatusNotFound, e.do(http.MethodDelete, "/api/repositories/web", "", e.authed()...).Code)

	rec = e.do(http.MethodGet, "/api/nope", "", e.authedGet()...)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, wire.CodeNotFound, errCode(t, rec))
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
}

func TestStaticAssetsAndSPAFallback(t *testing.T) {
	e := newEnv(t)
	index := string(testAssets["index.html"].Data)
	for _, p := range []string{"/", "/index.html", "/repos", "/repos/new", "/repos/app", "/sign-in", "/settings", "/runners"} {
		rec := e.do(http.MethodGet, p, "")
		require.Equal(t, http.StatusOK, rec.Code, p)
		require.Equal(t, index, rec.Body.String(), p)
		require.Contains(t, rec.Header().Get("Content-Type"), "text/html", p)
	}
	rec := e.do(http.MethodGet, "/app.js", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "javascript", "ES modules need a JavaScript MIME type")
	require.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
	etag := rec.Header().Get("ETag")
	require.NotEmpty(t, etag)
	require.Equal(t, http.StatusNotModified, e.do(http.MethodGet, "/app.js", "", header("If-None-Match", etag)).Code)

	require.Equal(t, http.StatusOK, e.do(http.MethodGet, "/views/overview.js", "").Code)
	require.Contains(t, e.do(http.MethodGet, "/app.css", "").Header().Get("Content-Type"), "text/css")
	require.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/views/missing.js", "").Code, "a missing file is not answered with HTML")
	rec = e.do(http.MethodGet, "/views/../../../etc/passwd", "")
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code, "the mux cleans dot segments")
	require.Equal(t, "/etc/passwd", rec.Header().Get("Location"))
	require.Equal(t, index, e.do(http.MethodGet, "/etc/passwd", "").Body.String(), "only embedded files are ever served")
	require.Equal(t, http.StatusMethodNotAllowed, e.do(http.MethodPost, "/", "").Code)
	require.Equal(t, http.StatusOK, e.do(http.MethodHead, "/repos", "").Code)
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/", "/repos/app", "/app.js", "/api/status", "/api/nope"} {
		rec := e.do(http.MethodGet, p, "")
		h := rec.Header()
		csp := h.Get("Content-Security-Policy")
		require.Contains(t, csp, "default-src 'self'", p)
		require.Contains(t, csp, "script-src 'self';", p)
		require.NotContains(t, csp, "unsafe-inline", p)
		require.NotContains(t, csp, "unsafe-eval", p)
		require.Contains(t, csp, "style-src 'self' https://fonts.googleapis.com https://fonts.gstatic.com", p)
		require.Contains(t, csp, "frame-ancestors 'none'", p)
		require.Equal(t, "DENY", h.Get("X-Frame-Options"), p)
		require.Equal(t, "no-referrer", h.Get("Referrer-Policy"), p)
		require.Equal(t, "nosniff", h.Get("X-Content-Type-Options"), p)
	}
}

func TestNoAssets(t *testing.T) {
	keys, err := OpenKeyStore(t.TempDir()+"/k", KeyStoreOptions{Group: "-"}, nil)
	require.NoError(t, err)
	srv, err := New(Options{Control: newFakeControl(), Keys: keys, Assets: fstest.MapFS{}})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusNotFound, rec.Code)

	_, err = New(Options{Keys: keys})
	require.Error(t, err)
}

// TestRealBrowserFlow drives the server over TCP with a cookie jar, as a
// browser would: sign in, call the API, rotate the key, get signed out.
func TestRealBrowserFlow(t *testing.T) {
	e := newEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.srv.ServeListener(ctx, ln) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })

	base := "http://" + ln.Addr().String()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	hc := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	send := func(method, path, body string, csrfHeader bool) int {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		require.NoError(t, err)
		if csrfHeader {
			req.Header.Set(CSRFHeader, "1")
		}
		resp, err := hc.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	require.Equal(t, http.StatusUnauthorized, send(http.MethodGet, "/api/status", "", false))
	require.Equal(t, http.StatusNoContent, send(http.MethodPost, "/api/session", `{"key":"`+e.keys.Key()+`","remember":true}`, true))
	u, _ := url.Parse(base)
	require.Len(t, jar.Cookies(u), 1)
	require.Equal(t, http.StatusOK, send(http.MethodGet, "/api/status", "", false))
	_, err = e.keys.Rotate()
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, send(http.MethodGet, "/api/status", "", false))
}
