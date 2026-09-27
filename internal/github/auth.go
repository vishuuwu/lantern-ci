package github

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/fastcode/lantern/internal/core"
)

const (
	credTypePAT = "pat"
	credTypeApp = "app"

	// jwtBackdate absorbs clock skew between us and GitHub, as GitHub's docs
	// recommend; jwtLifetime stays under GitHub's 10 minute maximum.
	jwtBackdate = 60 * time.Second
	jwtLifetime = 9 * time.Minute
	// tokenRefreshMargin renews installation tokens well before they expire
	// so a long request never starts with a token about to lapse.
	tokenRefreshMargin = 5 * time.Minute
)

// tokenSource yields the bearer token for API requests.
type tokenSource interface {
	token(ctx context.Context) (string, error)
	// invalidate drops any cached token after GitHub rejected it.
	invalidate()
}

type staticToken string

func (s staticToken) token(context.Context) (string, error) { return string(s), nil }
func (staticToken) invalidate()                             {}
func (staticToken) String() string                          { return "REDACTED" }
func (staticToken) GoString() string                        { return "REDACTED" }

// appTokenSource mints GitHub App installation tokens and caches them until
// shortly before expiry. It is safe for concurrent use; concurrent callers
// that find the cache stale wait for a single refresh.
type appTokenSource struct {
	clientID       string
	installationID int64
	key            *rsa.PrivateKey
	baseURL        string
	userAgent      string
	httpClient     *http.Client
	now            func() time.Time

	mu      sync.Mutex
	cached  string
	expires time.Time
}

func newAppTokenSource(cred core.Credential, baseURL, userAgent string, hc *http.Client, now func() time.Time) (*appTokenSource, error) {
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(cred.PrivateKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("parse GitHub App private key for credential %q: %w", cred.Ref, err)
	}
	return &appTokenSource{
		clientID:       cred.AppClientID,
		installationID: cred.InstallationID,
		key:            key,
		baseURL:        baseURL,
		userAgent:      userAgent,
		httpClient:     hc,
		now:            now,
	}, nil
}

func (a *appTokenSource) String() string {
	return fmt.Sprintf("appTokenSource{clientID: %s, installationID: %d, key: REDACTED}", a.clientID, a.installationID)
}

func (a *appTokenSource) GoString() string { return a.String() }

func (a *appTokenSource) invalidate() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cached = ""
	a.expires = time.Time{}
}

func (a *appTokenSource) token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cached != "" && a.now().Before(a.expires.Add(-tokenRefreshMargin)) {
		return a.cached, nil
	}
	tok, exp, err := a.mint(ctx)
	if err != nil {
		return "", err
	}
	a.cached, a.expires = tok, exp
	return tok, nil
}

// appJWT signs the short-lived JWT that authenticates as the App itself.
func (a *appTokenSource) appJWT() (string, error) {
	now := a.now()
	claims := jwt.RegisteredClaims{
		Issuer:    a.clientID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-jwtBackdate)),
		ExpiresAt: jwt.NewNumericDate(now.Add(jwtLifetime)),
	}
	return jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(a.key)
}

func (a *appTokenSource) mint(ctx context.Context) (string, time.Time, error) {
	signed, err := a.appJWT()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign GitHub App JWT: %w", err)
	}
	path := "/app/installations/" + strconv.FormatInt(a.installationID, 10) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+path, bytes.NewReader(nil))
	if err != nil {
		return "", time.Time{}, err
	}
	setCommonHeaders(req, a.userAgent)
	req.Header.Set("Authorization", "Bearer "+signed)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("mint installation token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("mint installation token: read body: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("mint installation token for installation %d: %w",
			a.installationID, errorFromResponse(resp, body, http.MethodPost, path))
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("mint installation token: decode response: %w", err)
	}
	if out.Token == "" {
		return "", time.Time{}, fmt.Errorf("mint installation token: response has no token")
	}
	if out.ExpiresAt.IsZero() {
		// Installation tokens live one hour; be conservative if GitHub omits it.
		out.ExpiresAt = a.now().Add(time.Hour)
	}
	return out.Token, out.ExpiresAt, nil
}
