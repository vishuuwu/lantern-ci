package github

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/actions/scaleset"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// NewScalesetClient builds an actions/scaleset client for githubConfigURL
// (e.g. https://github.com/owner/repo) from a stored credential.
func NewScalesetClient(cred core.Credential, githubConfigURL string, sys scaleset.SystemInfo, logger *slog.Logger) (*scaleset.Client, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	opts := []scaleset.HTTPOption{scaleset.WithLogger(logger)}
	switch cred.Type {
	case credTypePAT:
		if cred.Token == "" {
			return nil, fmt.Errorf("scaleset client: credential %q has no token", cred.Ref)
		}
		c, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
			GitHubConfigURL:     githubConfigURL,
			PersonalAccessToken: cred.Token,
			SystemInfo:          sys,
		}, opts...)
		if err != nil {
			return nil, fmt.Errorf("scaleset client for %s with credential %q: %w", githubConfigURL, cred.Ref, err)
		}
		return c, nil
	case credTypeApp:
		c, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: githubConfigURL,
			GitHubAppAuth: scaleset.GitHubAppAuth{
				ClientID:       cred.AppClientID,
				InstallationID: cred.InstallationID,
				PrivateKey:     cred.PrivateKeyPEM,
			},
			SystemInfo: sys,
		}, opts...)
		if err != nil {
			return nil, fmt.Errorf("scaleset client for %s with App credential %q: %w", githubConfigURL, cred.Ref, err)
		}
		return c, nil
	default:
		return nil, fmt.Errorf("scaleset client: credential %q has unsupported type %q (want pat or app)", cred.Ref, cred.Type)
	}
}

// ConfigURL returns the scale set configuration URL for a Repository:
// <githubURL or https://github.com>/<owner>/<name>.
func ConfigURL(repo v1alpha1.Repository) string {
	base := strings.TrimRight(repo.Spec.GitHubURL, "/")
	if base == "" {
		base = "https://github.com"
	}
	return base + "/" + repo.Spec.GitHub
}

// Factory returns a constructor for per-repository clients, suitable for
// preflight.Options.GitHubFactory. httpClient may be nil.
func Factory(httpClient *http.Client, userAgent string, logger *slog.Logger) func(v1alpha1.Repository, core.Credential) (core.GitHub, error) {
	return func(repo v1alpha1.Repository, cred core.Credential) (core.GitHub, error) {
		base, err := APIBaseURL(repo.Spec.GitHubURL)
		if err != nil {
			return nil, err
		}
		return New(Options{
			BaseURL:    base,
			Repo:       repo.Spec.GitHub,
			Credential: cred,
			HTTPClient: httpClient,
			UserAgent:  userAgent,
		}, logger)
	}
}
