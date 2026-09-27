package v1alpha1

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func validRepo() Repository {
	r := Repository{
		Metadata: ObjectMeta{Name: "notetaker"},
		Spec: RepositorySpec{
			GitHub:        "example-org/note.taker_2",
			CredentialRef: "notetaker-pat",
		},
	}
	Default(&r, Defaults{})
	return r
}

func TestDefault(t *testing.T) {
	var r Repository
	Default(&r, Defaults{Labels: []string{"self-hosted", "ci"}, Profile: "heavy"})
	require.Equal(t, APIVersion, r.APIVersion)
	require.Equal(t, KindRepo, r.Kind)
	require.Equal(t, []string{"self-hosted", "ci"}, r.Spec.Labels)
	require.Equal(t, "heavy", r.Spec.Profile)
	require.Equal(t, DefaultRunnerGroup, r.Spec.RunnerGroup)
	require.Equal(t, ForkPolicyDeny, r.Spec.ForkPolicy)
	require.Equal(t, CanaryPassive, r.Spec.Canary.Mode)
	require.Equal(t, DefaultCanaryTimeout, r.Spec.Canary.Timeout)
	require.Equal(t, DefaultCutoverVar, r.Spec.Cutover.Variable)
	require.Equal(t, DefaultGitHubURL, r.Spec.GitHubURL)

	// Idempotent and never overrides user values.
	r2 := r
	Default(&r2, Defaults{Profile: "light"})
	require.Equal(t, r, r2)

	var bare Repository
	Default(&bare, Defaults{})
	require.Equal(t, DefaultLabels(), bare.Spec.Labels)
	require.Equal(t, DefaultProfile, bare.Spec.Profile)
}

func TestDefaultDoesNotAliasDefaults(t *testing.T) {
	d := Defaults{Labels: []string{"a"}}
	var r Repository
	Default(&r, d)
	r.Spec.Labels[0] = "mutated"
	require.Equal(t, "a", d.Labels[0])
}

func TestValidateOK(t *testing.T) {
	r := validRepo()
	r.Spec.IgnoreJobs = []string{"deploy.yml:*", "ci.yaml:deploy-staging"}
	r.Spec.Cache.MaxBytes = "40Gi"
	r.Spec.Canary = CanarySpec{Mode: CanaryDispatch, Workflow: "ci.yml", Timeout: "45m"}
	r.Spec.Env = map[string]string{"NODE_OPTIONS": "--max-old-space-size=4096"}
	require.NoError(t, Validate(r))
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Repository)
		fields []string
	}{
		{"github not owner/name", func(r *Repository) { r.Spec.GitHub = "justname" }, []string{"spec.github"}},
		{"github extra slash", func(r *Repository) { r.Spec.GitHub = "a/b/c" }, []string{"spec.github"}},
		{"github bad owner", func(r *Repository) { r.Spec.GitHub = "-bad/x" }, []string{"spec.github"}},
		{"name uppercase", func(r *Repository) { r.Metadata.Name = "Bad" }, []string{"metadata.name"}},
		{"name too long", func(r *Repository) { r.Metadata.Name = strings.Repeat("a", 41) }, []string{"metadata.name"}},
		{"name empty", func(r *Repository) { r.Metadata.Name = "" }, []string{"metadata.name"}},
		{"labels empty", func(r *Repository) { r.Spec.Labels = nil }, []string{"spec.labels"}},
		{"hosted label", func(r *Repository) { r.Spec.Labels = []string{"self-hosted", "ubuntu-latest"} }, []string{"spec.labels[1]"}},
		{"bad label", func(r *Repository) { r.Spec.Labels = []string{"has space"} }, []string{"spec.labels[0]"}},
		{"dup label", func(r *Repository) { r.Spec.Labels = []string{"ci", "CI"} }, []string{"spec.labels[1]"}},
		{"credentialRef slash", func(r *Repository) { r.Spec.CredentialRef = "../etc" }, []string{"spec.credentialRef"}},
		{"credentialRef empty", func(r *Repository) { r.Spec.CredentialRef = "" }, []string{"spec.credentialRef"}},
		{"ignoreJobs", func(r *Repository) { r.Spec.IgnoreJobs = []string{"ci.yml", "ci.txt:x", "ok.yml:*"} }, []string{"spec.ignoreJobs[0]", "spec.ignoreJobs[1]"}},
		{"dispatch needs workflow", func(r *Repository) { r.Spec.Canary.Mode = CanaryDispatch }, []string{"spec.canary.workflow"}},
		{"canary mode", func(r *Repository) { r.Spec.Canary.Mode = "sometimes" }, []string{"spec.canary.mode"}},
		{"canary timeout", func(r *Repository) { r.Spec.Canary.Timeout = "soon" }, []string{"spec.canary.timeout"}},
		{"maxBytes", func(r *Repository) { r.Spec.Cache.MaxBytes = "lots" }, []string{"spec.cache.maxBytes"}},
		{"forkPolicy", func(r *Repository) { r.Spec.ForkPolicy = "github-hosted" }, []string{"spec.forkPolicy"}},
		{"reserved env", func(r *Repository) { r.Spec.Env = map[string]string{"LANTERN_DOCKERD": "0"} }, []string{"spec.env[LANTERN_DOCKERD]"}},
		{"cutover var", func(r *Repository) { r.Spec.Cutover.Variable = "GITHUB_X" }, []string{"spec.cutover.variable"}},
		{"negative jobs", func(r *Repository) { r.Spec.MaxConcurrentJobs = -1 }, []string{"spec.maxConcurrentJobs"}},
		{"kind", func(r *Repository) { r.Kind = "Deployment" }, []string{"kind"}},
		{"aggregates", func(r *Repository) {
			r.Spec.GitHub = ""
			r.Metadata.Name = "x_y"
			r.Spec.Labels = []string{"windows-2022"}
		}, []string{"metadata.name", "spec.github", "spec.labels[0]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validRepo()
			tt.mutate(&r)
			err := Validate(r)
			var verr *ValidationError
			require.True(t, errors.As(err, &verr), "want *ValidationError, got %v", err)
			var got []string
			for _, fe := range verr.Errors {
				got = append(got, fe.Field)
			}
			require.Equal(t, tt.fields, got, err.Error())
		})
	}
}

func TestIsGitHubHostedLabel(t *testing.T) {
	for _, l := range []string{"ubuntu-latest", "Ubuntu-24.04", "ubuntu-24.04-arm", "windows-2022", "windows-11-arm", "macos-15-xlarge", "macos-latest"} {
		require.True(t, IsGitHubHostedLabel(l), l)
	}
	for _, l := range []string{"self-hosted", "ubuntu-gpu", "lantern", "linux", "macos"} {
		require.False(t, IsGitHubHostedLabel(l), l)
	}
}

func TestParseBytes(t *testing.T) {
	tests := []struct {
		in   string
		want int64
		err  bool
	}{
		{"1048576", 1 << 20, false},
		{"40Gi", 40 << 30, false},
		{"512Mi", 512 << 20, false},
		{"1.5G", 1_500_000_000, false},
		{"2k", 2000, false},
		{"0.5Ki", 512, false},
		{"", 0, true},
		{"-1Gi", 0, true},
		{"1/2", 0, true},
		{"1e3", 0, true},
		{"Gi", 0, true},
		{"1.2.3", 0, true},
		{"9Ei", 0, true},
	}
	for _, tt := range tests {
		got, err := ParseBytes(tt.in)
		if tt.err {
			require.Error(t, err, tt.in)
			continue
		}
		require.NoError(t, err, tt.in)
		require.Equal(t, tt.want, got, tt.in)
	}
}

func TestSetCondition(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	var conds []Condition

	require.True(t, SetCondition(&conds, Condition{Type: CondReady, Status: ConditionFalse, Reason: "A"}, t0))
	require.Equal(t, t0, conds[0].LastTransitionTime)

	// Same status: reason updates, transition time is preserved.
	require.True(t, SetCondition(&conds, Condition{Type: CondReady, Status: ConditionFalse, Reason: "B"}, t1))
	require.Equal(t, t0, conds[0].LastTransitionTime)
	require.Equal(t, "B", conds[0].Reason)
	require.False(t, SetCondition(&conds, Condition{Type: CondReady, Status: ConditionFalse, Reason: "B"}, t1))

	// Status change moves the transition time.
	require.True(t, SetCondition(&conds, Condition{Type: CondReady, Status: ConditionTrue, Reason: "B"}, t1))
	require.Equal(t, t1, conds[0].LastTransitionTime)
	require.True(t, IsTrue(conds, CondReady))
	require.False(t, IsTrue(conds, CondHealthy))
	require.Nil(t, FindCondition(conds, CondHealthy))

	SetCondition(&conds, Condition{Type: CondHealthy, Status: ConditionUnknown}, t1)
	require.Len(t, conds, 2)
}

func TestCRD(t *testing.T) {
	var crd map[string]any
	require.NoError(t, yaml.Unmarshal(CRD(), &crd))
	require.Equal(t, "apiextensions.k8s.io/v1", crd["apiVersion"])
	require.Equal(t, "CustomResourceDefinition", crd["kind"])
	require.Equal(t, "repositories."+Group, dig(t, crd, "metadata", "name"))

	version := dig(t, crd, "spec", "versions").([]any)[0].(map[string]any)
	require.Equal(t, Version, version["name"])
	require.NotNil(t, dig(t, version, "subresources", "status"))
	var cols []string
	for _, c := range version["additionalPrinterColumns"].([]any) {
		cols = append(cols, c.(map[string]any)["name"].(string))
	}
	require.Equal(t, []string{"GitHub", "Phase", "Running", "Ready", "Age"}, cols)

	schema := dig(t, version, "schema", "openAPIV3Schema", "properties").(map[string]any)
	assertCovers(t, reflect.TypeFor[RepositorySpec](), schema["spec"].(map[string]any), "spec")
	assertCovers(t, reflect.TypeFor[RepositoryStatus](), schema["status"].(map[string]any), "status")

	spec := schema["spec"].(map[string]any)
	require.ElementsMatch(t, []any{"github", "credentialRef"}, spec["required"])
	fork := dig(t, spec, "properties", "forkPolicy").(map[string]any)
	require.Contains(t, fork["enum"], "require-approval")
	require.Equal(t, "deny", fork["default"])
}

// assertCovers checks that every JSON field of t (recursively) has a
// property in the schema.
func assertCovers(t *testing.T, typ reflect.Type, schema map[string]any, path string) {
	t.Helper()
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
		if schema["type"] == "array" {
			schema = schema["items"].(map[string]any)
		}
	}
	if typ.Kind() != reflect.Struct || typ == reflect.TypeFor[time.Time]() {
		return
	}
	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok, "%s has no properties", path)
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		prop, ok := props[name].(map[string]any)
		require.True(t, ok, "schema is missing %s.%s", path, name)
		assertCovers(t, f.Type, prop, path+"."+name)
	}
}

func dig(t *testing.T, m map[string]any, keys ...string) any {
	t.Helper()
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		require.True(t, ok, "not a map at %s", k)
		cur = mm[k]
	}
	return cur
}
