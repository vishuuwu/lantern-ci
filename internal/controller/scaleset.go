package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// ScaleSetAPI is the part of *scaleset.Client the controller uses. It exists
// so tests can fake the Actions service; production code wraps the real
// client with WrapScaleSetClient.
type ScaleSetAPI interface {
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	UpdateRunnerScaleSet(ctx context.Context, id int, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	DeleteRunnerScaleSet(ctx context.Context, id int) error
	GetRunnerGroupByName(ctx context.Context, name string) (*scaleset.RunnerGroup, error)
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
	// MessageSessionClient creates a long-poll session for the scale set.
	MessageSessionClient(ctx context.Context, scaleSetID int, owner string) (SessionClient, error)
}

// SessionClient is a live message session. Close deletes the session on the
// service so a successor can create one without a conflict.
type SessionClient interface {
	listener.Client
	Close(ctx context.Context) error
}

// WrapScaleSetClient adapts *scaleset.Client to ScaleSetAPI.
func WrapScaleSetClient(c *scaleset.Client) ScaleSetAPI { return scaleSetClient{c} }

type scaleSetClient struct{ *scaleset.Client }

func (c scaleSetClient) MessageSessionClient(ctx context.Context, scaleSetID int, owner string) (SessionClient, error) {
	s, err := c.Client.MessageSessionClient(ctx, scaleSetID, owner)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// NewScaleSetFactory returns the production ScaleSetFactory: one scaleset
// client per repository, authenticated with a PAT or a GitHub App.
func NewScaleSetFactory(version string) func(v1alpha1.Repository, core.Credential) (ScaleSetAPI, error) {
	return func(repo v1alpha1.Repository, cred core.Credential) (ScaleSetAPI, error) {
		base := strings.TrimRight(repo.Spec.GitHubURL, "/")
		if base == "" {
			base = "https://github.com"
		}
		configURL := base + "/" + repo.Spec.GitHub
		info := scaleset.SystemInfo{System: "lantern", Version: version, Subsystem: "controller"}
		var (
			c   *scaleset.Client
			err error
		)
		switch cred.Type {
		case "app":
			c, err = scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
				GitHubConfigURL: configURL,
				GitHubAppAuth: scaleset.GitHubAppAuth{
					ClientID:       cred.AppClientID,
					InstallationID: cred.InstallationID,
					PrivateKey:     cred.PrivateKeyPEM,
				},
				SystemInfo: info,
			})
		case "pat", "":
			if cred.Token == "" {
				return nil, errors.New("credential has no token")
			}
			c, err = scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
				GitHubConfigURL:     configURL,
				PersonalAccessToken: cred.Token,
				SystemInfo:          info,
			})
		default:
			return nil, fmt.Errorf("unsupported credential type %q", cred.Type)
		}
		if err != nil {
			return nil, fmt.Errorf("creating scaleset client for %s: %w", repo.Spec.GitHub, err)
		}
		return WrapScaleSetClient(c), nil
	}
}

// isSessionConflict reports whether err means another listener still owns
// the scale set's message session (HTTP 409 TaskAgentSessionConflict). This
// happens after a crash until the old session expires on the service side.
func isSessionConflict(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "409") || strings.Contains(s, "conflict")
}
