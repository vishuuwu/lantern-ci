package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

const testRepo = "acme/widgets"

// fakeAPI is a scripted GitHub API: handlers are keyed by "METHOD /path"
// (without query string) and every request is recorded.
type fakeAPI struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	handlers map[string]http.HandlerFunc
	calls    []string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, handlers: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.calls = append(f.calls, key)
		h := f.handlers[key]
		f.mu.Unlock()
		if h == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		h(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) handle(key string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[key] = h
}

func (f *fakeAPI) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == key {
			n++
		}
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func patCred(tok string) core.Credential {
	return core.Credential{Ref: "test", Type: "pat", Token: tok}
}

func newTestClient(t *testing.T, f *fakeAPI, cred core.Credential) *Client {
	t.Helper()
	c, err := New(Options{BaseURL: f.srv.URL, Repo: testRepo, Credential: cred, HTTPClient: f.srv.Client()}, nil)
	require.NoError(t, err)
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

func rp(suffix string) string { return "/repos/" + testRepo + suffix }

func TestAPIBaseURL(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{"", "https://api.github.com", false},
		{"https://github.com", "https://api.github.com", false},
		{"https://github.com/", "https://api.github.com", false},
		{"https://ghes.example.com", "https://ghes.example.com/api/v3", false},
		{"https://ghes.example.com/api/v3", "https://ghes.example.com/api/v3", false},
		{"https://acme.ghe.com", "https://api.acme.ghe.com", false},
		{"not a url", "", true},
		{"ftp://x", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := APIBaseURL(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestNewValidates(t *testing.T) {
	_, err := New(Options{Repo: "no-slash", Credential: patCred("ghp_x")}, nil)
	require.Error(t, err)
	_, err = New(Options{Repo: testRepo, Credential: core.Credential{Type: "pat"}}, nil)
	require.Error(t, err)
	_, err = New(Options{Repo: testRepo, Credential: core.Credential{Type: "oauth", Token: "x"}}, nil)
	require.Error(t, err)
	_, err = New(Options{Repo: testRepo, Credential: core.Credential{Type: "app", AppClientID: "Iv1", InstallationID: 1, PrivateKeyPEM: "junk"}}, nil)
	require.Error(t, err)
}

func TestProbeTokenInfo(t *testing.T) {
	repoBody := map[string]any{
		"full_name": testRepo, "private": true, "visibility": "internal", "default_branch": "main",
		"archived": false, "fork": false, "owner": map[string]any{"login": "acme", "type": "Organization"},
	}
	tests := []struct {
		name       string
		token      string
		headers    map[string]string
		wantKind   string
		wantScopes []string
		wantExpiry string
	}{
		{"classic", "ghp_abc", map[string]string{"X-OAuth-Scopes": "repo, workflow"}, TokenClassicPAT, []string{"repo", "workflow"}, ""},
		{"fine-grained with expiry", "github_pat_abc", map[string]string{"GitHub-Authentication-Token-Expiration": "2026-10-02 12:00:00 UTC"}, TokenFineGrainedPAT, nil, "2026-10-02T12:00:00Z"},
		{"fine-grained offset expiry", "github_pat_abc", map[string]string{"GitHub-Authentication-Token-Expiration": "2026-10-02 12:00:00 +0200"}, TokenFineGrainedPAT, nil, "2026-10-02T10:00:00Z"},
		{"installation token", "ghs_abc", nil, TokenApp, nil, ""},
		{"unknown prefix with scopes header", "gho_abc", map[string]string{"X-OAuth-Scopes": ""}, TokenClassicPAT, nil, ""},
		{"unknown", "abc", nil, TokenUnknown, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeAPI(t)
			f.handle("GET "+rp(""), func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer "+tt.token, r.Header.Get("Authorization"))
				require.Equal(t, "application/vnd.github+json", r.Header.Get("Accept"))
				for k, v := range tt.headers {
					w.Header().Set(k, v)
				}
				w.Header().Set("X-RateLimit-Remaining", "4999")
				writeJSON(w, 200, repoBody)
			})
			c := newTestClient(t, f, patCred(tt.token))
			info, tok, err := c.Probe(context.Background())
			require.NoError(t, err)
			require.Equal(t, core.RepoInfo{FullName: testRepo, Private: true, Visibility: "internal", DefaultBranch: "main", Owner: "acme", OwnerIsOrg: true}, info)
			require.Equal(t, tt.wantKind, tok.Kind)
			require.Equal(t, tt.wantScopes, tok.Scopes)
			require.Equal(t, 4999, tok.RateRemain)
			if tt.wantExpiry == "" {
				require.Nil(t, tok.ExpiresAt)
			} else {
				require.NotNil(t, tok.ExpiresAt)
				require.Equal(t, tt.wantExpiry, tok.ExpiresAt.Format(time.RFC3339))
			}
		})
	}
}

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header map[string]string
		body   string
		check  func(t *testing.T, err error)
		calls  int
	}{
		{"404", 404, nil, `{"message":"Not Found"}`, func(t *testing.T, err error) { require.ErrorIs(t, err, ErrNotFound) }, 1},
		{"401", 401, nil, `{"message":"Bad credentials"}`, func(t *testing.T, err error) { require.ErrorIs(t, err, ErrUnauthorized) }, 1},
		{"403 permission", 403, map[string]string{"X-Accepted-GitHub-Permissions": "administration=write"}, `{"message":"Resource not accessible by personal access token"}`,
			func(t *testing.T, err error) {
				var fe *ErrForbidden
				require.ErrorAs(t, err, &fe)
				require.Equal(t, "administration:write", fe.MissingPermission)
				require.False(t, fe.IsPolicy())
			}, 1},
		{"403 primary rate limit", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1800000000"}, `{"message":"API rate limit exceeded"}`,
			func(t *testing.T, err error) {
				var rl *ErrRateLimited
				require.ErrorAs(t, err, &rl)
				require.False(t, rl.Secondary)
				require.Equal(t, int64(1800000000), rl.Reset.Unix())
			}, 1},
		{"429 secondary exhausts retries", 429, map[string]string{"Retry-After": "1"}, `{"message":"You have exceeded a secondary rate limit"}`,
			func(t *testing.T, err error) {
				var rl *ErrRateLimited
				require.ErrorAs(t, err, &rl)
				require.True(t, rl.Secondary)
			}, 4},
		{"500 exhausts retries", 500, nil, `oops`,
			func(t *testing.T, err error) {
				var ae *APIError
				require.ErrorAs(t, err, &ae)
				require.Equal(t, 500, ae.StatusCode)
			}, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeAPI(t)
			f.handle("GET "+rp(""), func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tt.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			c := newTestClient(t, f, patCred("ghp_x"))
			_, _, err := c.Probe(context.Background())
			require.Error(t, err)
			tt.check(t, err)
			require.Equal(t, tt.calls, f.count("GET "+rp("")))
		})
	}
}

func TestRetryRecoversAndHonoursRetryAfter(t *testing.T) {
	f := newFakeAPI(t)
	var n atomic.Int32
	f.handle("GET "+rp(""), func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			w.WriteHeader(502)
		case 2:
			w.Header().Set("Retry-After", "7")
			writeJSON(w, 403, map[string]string{"message": "You have exceeded a secondary rate limit"})
		default:
			writeJSON(w, 200, map[string]any{"full_name": testRepo})
		}
	})
	c := newTestClient(t, f, patCred("ghp_x"))
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	_, _, err := c.Probe(context.Background())
	require.NoError(t, err)
	require.Len(t, waits, 2)
	require.Equal(t, 7*time.Second, waits[1])
}

func TestPostNotRetriedOnServerError(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("POST "+rp("/actions/variables"), func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	c := newTestClient(t, f, patCred("ghp_x"))
	require.Error(t, c.SetVariable(context.Background(), "LANTERN_RUNNER", "x"))
	require.Equal(t, 1, f.count("POST "+rp("/actions/variables")))
}

func testRSAKeyPEM(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	p := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return key, string(p)
}

func TestAppInstallationToken(t *testing.T) {
	key, keyPEM := testRSAKeyPEM(t)
	f := newFakeAPI(t)
	var minted atomic.Int32
	now := time.Now()
	f.handle("POST /app/installations/42/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		claims := &jwt.RegisteredClaims{}
		_, err := jwt.ParseWithClaims(raw, claims, func(tok *jwt.Token) (any, error) {
			require.Equal(t, "RS256", tok.Method.Alg())
			return &key.PublicKey, nil
		}, jwt.WithTimeFunc(func() time.Time { return now }))
		require.NoError(t, err)
		require.Equal(t, "Iv1.client", claims.Issuer)
		require.Equal(t, 10*time.Minute, claims.ExpiresAt.Sub(claims.IssuedAt.Time))
		i := minted.Add(1)
		writeJSON(w, 201, map[string]any{"token": fmt.Sprintf("ghs_tok%d", i), "expires_at": now.Add(time.Hour)})
	})
	var seen sync.Map
	f.handle("GET "+rp(""), func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("Authorization"), true)
		writeJSON(w, 200, map[string]any{"full_name": testRepo})
	})
	cred := core.Credential{Ref: "app", Type: "app", AppClientID: "Iv1.client", InstallationID: 42, PrivateKeyPEM: keyPEM}
	c := newTestClient(t, f, cred)
	clock := now
	var clockMu sync.Mutex
	c.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, tok, err := c.Probe(context.Background())
			require.NoError(t, err)
			require.Equal(t, TokenApp, tok.Kind)
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, minted.Load(), "concurrent callers share one installation token")

	// Inside the refresh margin the token is renewed.
	clockMu.Lock()
	clock = now.Add(56 * time.Minute)
	clockMu.Unlock()
	now = clock
	_, _, err := c.Probe(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2, minted.Load())
	_, ok := seen.Load("Bearer ghs_tok2")
	require.True(t, ok)
}

func TestAppTokenRevokedIsReminted(t *testing.T) {
	_, keyPEM := testRSAKeyPEM(t)
	f := newFakeAPI(t)
	var minted atomic.Int32
	f.handle("POST /app/installations/7/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		i := minted.Add(1)
		writeJSON(w, 201, map[string]any{"token": fmt.Sprintf("ghs_%d", i), "expires_at": time.Now().Add(time.Hour)})
	})
	f.handle("GET "+rp(""), func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer ghs_1" {
			writeJSON(w, 401, map[string]string{"message": "Bad credentials"})
			return
		}
		writeJSON(w, 200, map[string]any{"full_name": testRepo})
	})
	c := newTestClient(t, f, core.Credential{Ref: "app", Type: "app", AppClientID: "123", InstallationID: 7, PrivateKeyPEM: keyPEM})
	_, _, err := c.Probe(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2, minted.Load())
}

func TestAppMintRejected(t *testing.T) {
	_, keyPEM := testRSAKeyPEM(t)
	f := newFakeAPI(t)
	f.handle("POST /app/installations/7/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 401, map[string]string{"message": "A JSON web token could not be decoded"})
	})
	c := newTestClient(t, f, core.Credential{Ref: "app", Type: "app", AppClientID: "123", InstallationID: 7, PrivateKeyPEM: keyPEM})
	_, _, err := c.Probe(context.Background())
	require.ErrorIs(t, err, ErrUnauthorized)
	require.Equal(t, 1, f.count("POST /app/installations/7/access_tokens"))
}

func TestCheckPermission(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("GET "+rp("/actions/workflows"), func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "1", r.URL.Query().Get("per_page"))
		writeJSON(w, 200, map[string]any{"total_count": 0})
	})
	f.handle("POST "+rp("/actions/runners/registration-token"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Accepted-GitHub-Permissions", "administration=write")
		writeJSON(w, 403, map[string]string{"message": "Resource not accessible by personal access token"})
	})
	f.handle("GET "+rp("/actions/runners"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 403, map[string]string{"message": "Repository level self-hosted runners are disabled by the organization policy"})
	})
	// contents: no handler -> 404, which means the directory is missing.
	c := newTestClient(t, f, patCred("github_pat_x"))
	ctx := context.Background()

	ok, missing, err := c.CheckPermission(ctx, "actions:read")
	require.NoError(t, err)
	require.True(t, ok)
	require.Empty(t, missing)

	ok, missing, err = c.CheckPermission(ctx, "administration:write")
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, "administration:write", missing)

	ok, _, err = c.CheckPermission(ctx, "contents:read")
	require.NoError(t, err)
	require.True(t, ok)

	ok, _, err = c.CheckPermission(ctx, "administration:read")
	require.False(t, ok)
	var fe *ErrForbidden
	require.ErrorAs(t, err, &fe)
	require.True(t, fe.IsPolicy())

	_, _, err = c.CheckPermission(ctx, "variables:write")
	require.ErrorIs(t, err, ErrUnverifiable)
	_, _, err = c.CheckPermission(ctx, "packages:write")
	require.Error(t, err)
}

func TestActionsPermissionsToleratesUnreadableFields(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("GET "+rp("/actions/permissions"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"enabled": true, "allowed_actions": "local_only", "sha_pinning_required": true})
	})
	f.handle("GET "+rp("/actions/permissions/fork-pr-contributor-approval"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 403, map[string]string{"message": "Resource not accessible by personal access token"})
	})
	f.handle("GET "+rp("/actions/permissions/workflow"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"default_workflow_permissions": "read", "can_approve_pull_request_reviews": false})
	})
	c := newTestClient(t, f, patCred("github_pat_x"))
	pol, err := c.ActionsPermissions(context.Background())
	require.NoError(t, err)
	require.Equal(t, core.ActionsPolicy{
		Enabled: true, AllowedActions: "local_only", SHAPinningRequired: true,
		DefaultWorkflowPerms: "read", Unknown: []string{PolicyFieldForkApproval},
	}, pol)

	f.handle("GET "+rp("/actions/permissions"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 401, map[string]string{"message": "Bad credentials"})
	})
	_, err = c.ActionsPermissions(context.Background())
	require.ErrorIs(t, err, ErrUnauthorized)
}

func b64Wrapped(s string) string {
	enc := base64.StdEncoding.EncodeToString([]byte(s))
	var b strings.Builder
	for len(enc) > 60 {
		b.WriteString(enc[:60] + "\n")
		enc = enc[60:]
	}
	b.WriteString(enc)
	return b.String()
}

func TestListWorkflowFiles(t *testing.T) {
	f := newFakeAPI(t)
	ciYAML := "name: ci\non: push\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hello world, this is long enough to wrap base64\n"
	f.handle("GET "+rp("/contents/.github/workflows"), func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "feature/x", r.URL.Query().Get("ref"))
		writeJSON(w, 200, []map[string]any{
			{"name": "ci.yml", "path": ".github/workflows/ci.yml", "type": "file", "size": len(ciYAML)},
			{"name": "release.YAML", "path": ".github/workflows/release.YAML", "type": "file", "size": 10},
			{"name": "README.md", "path": ".github/workflows/README.md", "type": "file", "size": 10},
			{"name": "huge.yml", "path": ".github/workflows/huge.yml", "type": "file", "size": MaxWorkflowFileBytes + 1},
			{"name": "sub", "path": ".github/workflows/sub", "type": "dir", "size": 0},
		})
	})
	f.handle("GET "+rp("/contents/.github/workflows/ci.yml"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"encoding": "base64", "content": b64Wrapped(ciYAML)})
	})
	f.handle("GET "+rp("/contents/.github/workflows/release.YAML"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"encoding": "base64", "content": b64Wrapped("on: push\n")})
	})
	c := newTestClient(t, f, patCred("ghp_x"))
	files, err := c.ListWorkflowFiles(context.Background(), "feature/x")
	require.NoError(t, err)
	require.Equal(t, map[string][]byte{"ci.yml": []byte(ciYAML), "release.YAML": []byte("on: push\n")}, files)
	require.Zero(t, f.count("GET "+rp("/contents/.github/workflows/huge.yml")))

	// No workflows directory at all.
	f2 := newFakeAPI(t)
	files, err = newTestClient(t, f2, patCred("ghp_x")).ListWorkflowFiles(context.Background(), "")
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestListRunnersPaginates(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("GET "+rp("/actions/runners"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?per_page=100&page=2>; rel="next", <%s%s?per_page=100&page=2>; rel="last"`, f.srv.URL, rp("/actions/runners"), f.srv.URL, rp("/actions/runners")))
			writeJSON(w, 200, map[string]any{"runners": []map[string]any{
				{"id": 1, "name": "a", "status": "online", "busy": true, "labels": []map[string]string{{"name": "self-hosted"}, {"name": "billy-ci"}}},
			}})
		case "2":
			writeJSON(w, 200, map[string]any{"runners": []map[string]any{
				{"id": 2, "name": "b", "status": "offline", "labels": []map[string]string{{"name": "self-hosted"}}},
			}})
		}
	})
	c := newTestClient(t, f, patCred("ghp_x"))
	rs, err := c.ListRunners(context.Background())
	require.NoError(t, err)
	require.Equal(t, []core.GitHubRunner{
		{ID: 1, Name: "a", Status: "online", Busy: true, Labels: []string{"self-hosted", "billy-ci"}},
		{ID: 2, Name: "b", Status: "offline", Labels: []string{"self-hosted"}},
	}, rs)
}

func TestPaginationRefusesForeignHost(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("GET "+rp("/actions/runners"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://evil.example.com/steal>; rel="next"`)
		writeJSON(w, 200, map[string]any{"runners": []any{}})
	})
	_, err := newTestClient(t, f, patCred("ghp_x")).ListRunners(context.Background())
	require.ErrorContains(t, err, "refusing to follow link")
}

func TestDeleteRunner(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("DELETE "+rp("/actions/runners/5"), func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	c := newTestClient(t, f, patCred("ghp_x"))
	require.NoError(t, c.DeleteRunner(context.Background(), 5))
	require.NoError(t, c.DeleteRunner(context.Background(), 6), "already gone is success")
}

func TestVariables(t *testing.T) {
	f := newFakeAPI(t)
	store := map[string]string{"EXISTING": "old"}
	var mu sync.Mutex
	f.handle("POST "+rp("/actions/variables"), func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		mu.Lock()
		defer mu.Unlock()
		if _, ok := store[in["name"]]; ok {
			writeJSON(w, 409, map[string]string{"message": "Already exists"})
			return
		}
		store[in["name"]] = in["value"]
		w.WriteHeader(201)
	})
	f.handle("PATCH "+rp("/actions/variables/EXISTING"), func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		mu.Lock()
		store["EXISTING"] = in["value"]
		mu.Unlock()
		w.WriteHeader(204)
	})
	f.handle("GET "+rp("/actions/variables"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?per_page=30&page=2>; rel="next"`, f.srv.URL, rp("/actions/variables")))
			writeJSON(w, 200, map[string]any{"variables": []map[string]string{{"name": "A", "value": "1"}}})
			return
		}
		writeJSON(w, 200, map[string]any{"variables": []map[string]string{{"name": "B", "value": "2"}}})
	})
	f.handle("DELETE "+rp("/actions/variables/A"), func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })

	c := newTestClient(t, f, patCred("ghp_x"))
	ctx := context.Background()
	require.NoError(t, c.SetVariable(ctx, "NEW", `["self-hosted","lantern"]`))
	require.NoError(t, c.SetVariable(ctx, "EXISTING", "new"))
	require.Equal(t, map[string]string{"EXISTING": "new", "NEW": `["self-hosted","lantern"]`}, store)
	require.Error(t, c.SetVariable(ctx, "bad name", "x"))

	vars, err := c.ListVariables(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "1", "B": "2"}, vars)

	require.NoError(t, c.DeleteVariable(ctx, "A"))
	require.NoError(t, c.DeleteVariable(ctx, "MISSING"))
}

func TestDispatchWorkflow(t *testing.T) {
	t.Run("run details returned", func(t *testing.T) {
		f := newFakeAPI(t)
		f.handle("POST "+rp("/actions/workflows/ci.yml/dispatches"), func(w http.ResponseWriter, r *http.Request) {
			var in map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
			require.Equal(t, "main", in["ref"])
			require.Equal(t, true, in["return_run_details"])
			writeJSON(w, 200, map[string]any{"workflow_run_id": 991, "run_url": "x", "html_url": "y"})
		})
		id, err := newTestClient(t, f, patCred("ghp_x")).DispatchWorkflow(context.Background(), "ci.yml", "main")
		require.NoError(t, err)
		require.EqualValues(t, 991, id)
	})
	t.Run("204 falls back to listing runs", func(t *testing.T) {
		f := newFakeAPI(t)
		f.handle("GET "+rp(""), func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, map[string]any{"full_name": testRepo, "default_branch": "trunk"})
		})
		f.handle("POST "+rp("/actions/workflows/ci.yml/dispatches"), func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
		var polls atomic.Int32
		f.handle("GET "+rp("/actions/workflows/ci.yml/runs"), func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "trunk", r.URL.Query().Get("branch"))
			require.Equal(t, "workflow_dispatch", r.URL.Query().Get("event"))
			if polls.Add(1) == 1 {
				writeJSON(w, 200, map[string]any{"workflow_runs": []map[string]any{{"id": 1, "created_at": time.Now().Add(-time.Hour)}}})
				return
			}
			writeJSON(w, 200, map[string]any{"workflow_runs": []map[string]any{{"id": 77, "created_at": time.Now()}}})
		})
		id, err := newTestClient(t, f, patCred("ghp_x")).DispatchWorkflow(context.Background(), "ci.yml", "")
		require.NoError(t, err)
		require.EqualValues(t, 77, id)
	})
}

func TestGetWorkflowRun(t *testing.T) {
	t.Run("pull request", func(t *testing.T) {
		f := newFakeAPI(t)
		f.handle("GET "+rp("/actions/runs/123"), func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, map[string]any{
				"head_sha": "abc123def456", "head_branch": "fix-flaky", "event": "pull_request",
				"display_title": "Fix the flaky test", "html_url": "https://github.com/acme/widgets/actions/runs/123",
				"status": "completed", "conclusion": "success",
				"head_commit":   map[string]any{"message": "Fix the flaky test\n\nLong body here."},
				"pull_requests": []map[string]any{{"number": 42, "url": "https://api.github.com/repos/acme/widgets/pulls/42"}},
			})
		})
		run, err := newTestClient(t, f, patCred("ghp_x")).GetWorkflowRun(context.Background(), 123)
		require.NoError(t, err)
		require.Equal(t, core.WorkflowRun{
			RunID: 123, HeadSHA: "abc123def456", HeadBranch: "fix-flaky",
			PRNumber: 42, PRTitle: "Fix the flaky test", PRURL: "https://github.com/acme/widgets/pull/42",
			CommitMessage: "Fix the flaky test", Event: "pull_request", DisplayTitle: "Fix the flaky test",
			HTMLURL: "https://github.com/acme/widgets/actions/runs/123", Status: "completed", Conclusion: "success",
			FetchedAt: run.FetchedAt,
		}, run)
		require.False(t, run.FetchedAt.IsZero())
		require.True(t, run.Terminal())
	})
	t.Run("push with no pull request", func(t *testing.T) {
		f := newFakeAPI(t)
		f.handle("GET "+rp("/actions/runs/456"), func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, map[string]any{
				"head_sha": "deadbeef", "head_branch": "main", "event": "push",
				"display_title": "Bump version", "html_url": "https://github.com/acme/widgets/actions/runs/456",
				"status": "in_progress", "conclusion": "",
				"head_commit": map[string]any{"message": "Bump version"}, "pull_requests": []map[string]any{},
			})
		})
		run, err := newTestClient(t, f, patCred("ghp_x")).GetWorkflowRun(context.Background(), 456)
		require.NoError(t, err)
		require.Zero(t, run.PRNumber)
		require.Equal(t, "main", run.HeadBranch)
		require.Equal(t, "in_progress", run.Status)
		require.False(t, run.Terminal())
	})
	t.Run("run id required", func(t *testing.T) {
		f := newFakeAPI(t)
		_, err := newTestClient(t, f, patCred("ghp_x")).GetWorkflowRun(context.Background(), 0)
		require.Error(t, err)
	})
	t.Run("not found", func(t *testing.T) {
		f := newFakeAPI(t)
		_, err := newTestClient(t, f, patCred("ghp_x")).GetWorkflowRun(context.Background(), 999)
		require.ErrorIs(t, err, ErrNotFound)
	})
}

func TestStringRedacts(t *testing.T) {
	_, keyPEM := testRSAKeyPEM(t)
	f := newFakeAPI(t)
	for _, cred := range []core.Credential{
		patCred("ghp_supersecret"),
		{Ref: "app", Type: "app", AppClientID: "1", InstallationID: 2, PrivateKeyPEM: keyPEM},
	} {
		c := newTestClient(t, f, cred)
		for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%v", c), fmt.Sprintf("%#v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c.tokens)} {
			require.NotContains(t, s, "supersecret")
			require.NotContains(t, s, "PRIVATE KEY")
		}
	}
}

func TestNewScalesetClient(t *testing.T) {
	_, keyPEM := testRSAKeyPEM(t)
	sys := scaleset.SystemInfo{System: "lantern", Version: "test"}
	url := "https://github.com/" + testRepo

	c, err := NewScalesetClient(patCred("ghp_x"), url, sys, nil)
	require.NoError(t, err)
	require.NotNil(t, c)

	c, err = NewScalesetClient(core.Credential{Ref: "a", Type: "app", AppClientID: "Iv1", InstallationID: 3, PrivateKeyPEM: keyPEM}, url, sys, nil)
	require.NoError(t, err)
	require.NotNil(t, c)

	_, err = NewScalesetClient(core.Credential{Ref: "x", Type: "pat"}, url, sys, nil)
	require.Error(t, err)
	_, err = NewScalesetClient(core.Credential{Ref: "x", Type: "ssh"}, url, sys, nil)
	require.Error(t, err)
}

func TestFactoryAndConfigURL(t *testing.T) {
	repo := v1alpha1.Repository{Spec: v1alpha1.RepositorySpec{GitHub: testRepo, GitHubURL: "https://ghes.example.com"}}
	require.Equal(t, "https://ghes.example.com/"+testRepo, ConfigURL(repo))
	gh, err := Factory(nil, "", nil)(repo, patCred("ghp_x"))
	require.NoError(t, err)
	require.Equal(t, "https://ghes.example.com/api/v3", gh.(*Client).baseURL)
	_, err = Factory(nil, "", nil)(v1alpha1.Repository{Spec: v1alpha1.RepositorySpec{GitHub: "bad"}}, patCred("x"))
	require.Error(t, err)
}

func TestIdentity(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("GET /user", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"login": "bishal"}) })
	f.handle("GET /users/stencilman", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"type": "User"}) })
	c := newTestClient(t, f, patCred("github_pat_x"))

	login, typ := c.Identity(context.Background(), "stencilman")
	require.Equal(t, "bishal", login)
	require.Equal(t, "User", typ)

	// Unknown owner and no /user (e.g. App tokens) degrade to empty values.
	login, typ = c.Identity(context.Background(), "nobody")
	require.Equal(t, "bishal", login)
	require.Empty(t, typ)
}

// A private repository has no fork PR approval setting; GitHub answers 422.
func TestActionsPermissionsPrivateRepoForkSettingNotApplicable(t *testing.T) {
	f := newFakeAPI(t)
	f.handle("GET "+rp("/actions/permissions"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"enabled": true, "allowed_actions": "all"})
	})
	f.handle("GET "+rp("/actions/permissions/fork-pr-contributor-approval"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 422, map[string]string{"message": "Validation Failed"})
	})
	f.handle("GET "+rp("/actions/permissions/workflow"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"default_workflow_permissions": "read"})
	})
	c := newTestClient(t, f, patCred("github_pat_x"))
	pol, err := c.ActionsPermissions(context.Background())
	require.NoError(t, err)
	require.True(t, pol.Enabled)
	require.Equal(t, []string{PolicyFieldForkApproval}, pol.Unknown)
}
