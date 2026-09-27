package controller

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// ErrInvalid is core.ErrInvalid; Apply wraps it around a
// *v1alpha1.ValidationError so callers can use errors.Is or errors.As.
var ErrInvalid = core.ErrInvalid

const (
	labelSelfHosted      = "self-hosted"
	defaultCanaryTimeout = 30 * time.Minute
	defaultRunnerGroup   = v1alpha1.DefaultRunnerGroup
	runnerPrefix         = "lnt-"
	maxRepoInRunnerID    = 20
)

// defaulted fills unset fields with the shared API defaults plus the daemon's
// repository defaults. Defaults are persisted (Kubernetes-style), so
// `lanternctl get -o yaml` shows exactly what runs.
func (c *Controller) defaulted(r v1alpha1.Repository) v1alpha1.Repository {
	r.Spec.GitHub = strings.TrimSpace(r.Spec.GitHub)
	if r.Spec.RunnerGroup == "" {
		r.Spec.RunnerGroup = c.set.RunnerGroupDefault
	}
	v1alpha1.Default(&r, v1alpha1.Defaults{Labels: c.set.Defaults.Labels, Profile: c.set.Defaults.Profile})
	return r
}

// validate runs the shared schema validation and adds the checks only the
// daemon can make (profiles come from its config).
func (c *Controller) validate(r v1alpha1.Repository) error {
	var verr *v1alpha1.ValidationError
	if err := v1alpha1.Validate(r); err != nil && !errors.As(err, &verr) {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	var extra []v1alpha1.FieldError
	if scaleSetName(r.Spec.Labels) == "" {
		extra = append(extra, v1alpha1.FieldError{Field: "spec.labels",
			Detail: fmt.Sprintf("must contain a label besides %q; it names the scale set and keeps generic self-hosted jobs off Lantern", labelSelfHosted)})
	}
	if _, ok := c.set.Profiles[r.Spec.Profile]; !ok {
		extra = append(extra, v1alpha1.FieldError{Field: "spec.profile", Value: r.Spec.Profile,
			Detail: fmt.Sprintf("not defined in the daemon config (known: %s)", strings.Join(sortedKeys(c.set.Profiles), ", "))})
	}
	if len(extra) > 0 {
		if verr == nil {
			verr = &v1alpha1.ValidationError{Name: r.Metadata.Name}
		}
		verr.Errors = append(verr.Errors, extra...)
	}
	if verr == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrInvalid, verr)
}

// scaleSetName is the first label that is not "self-hosted".
func scaleSetName(labels []string) string {
	for _, l := range labels {
		if !strings.EqualFold(l, labelSelfHosted) {
			return l
		}
	}
	return ""
}

// newRunnerID returns "lnt-<repo, max 20 chars>-<8 hex>", DNS-safe.
func newRunnerID(repo string) string {
	var b [4]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails on supported platforms
	return runnerIDPrefix(repo) + hex.EncodeToString(b[:])
}

func runnerIDPrefix(repo string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(repo) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	s := sb.String()
	if len(s) > maxRepoInRunnerID {
		s = s[:maxRepoInRunnerID]
	}
	s = strings.Trim(s, "-")
	if s == "" {
		s = "repo"
	}
	return runnerPrefix + s + "-"
}

func sortedKeys(m map[string]core.Profile) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
