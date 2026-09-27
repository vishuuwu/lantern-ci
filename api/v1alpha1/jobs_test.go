package v1alpha1

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestJobsAccepts(t *testing.T) {
	sel := JobsSpec{
		NewJobs: NewJobsAuto,
		Run:     []string{"ci.yml:tests"},
		Known:   []string{"ci.yml:tests", "ci.yml:lint"},
	}
	manual := sel
	manual.NewJobs = NewJobsManual
	tests := []struct {
		name   string
		spec   JobsSpec
		key    string
		accept bool
		reason string
	}{
		{"no selection accepts all", JobsSpec{NewJobs: NewJobsManual}, "ci.yml:anything", true, AcceptNoSelection},
		{"no selection accepts unresolved", JobsSpec{}, "", true, AcceptNoSelection},
		{"selected", sel, "ci.yml:tests", true, AcceptSelected},
		{"selected is case-insensitive", sel, "ci.yml:TESTS", true, AcceptSelected},
		{"known but unticked", sel, "ci.yml:lint", false, AcceptNotSelected},
		{"known but unticked, manual", manual, "ci.yml:lint", false, AcceptNotSelected},
		{"new job, auto", sel, "ci.yml:e2e", true, AcceptNewAuto},
		{"new job, manual", manual, "ci.yml:e2e", false, AcceptNewManual},
		{"new job, unset policy is auto", JobsSpec{Known: []string{"a.yml:b"}}, "c.yml:d", true, AcceptNewAuto},
		{"unresolved is new, auto", sel, "", true, AcceptNewAuto},
		{"unresolved is new, manual", manual, "", false, AcceptNewManual},
		{"run only (no known)", JobsSpec{Run: []string{"a.yml:b"}, NewJobs: NewJobsManual}, "a.yml:b", true, AcceptSelected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := tt.spec.Accepts(tt.key)
			require.Equal(t, tt.accept, ok)
			require.Equal(t, tt.reason, reason)
		})
	}
}

func TestJobsDefaultAndValidate(t *testing.T) {
	r := validRepo()
	require.Equal(t, NewJobsAuto, r.Spec.Jobs.NewJobs)

	r.Spec.Jobs = JobsSpec{NewJobs: NewJobsManual, Run: []string{"ci.yml:tests"}, Known: []string{"ci.yml:tests", "deploy.yaml:ship_it"}}
	require.NoError(t, Validate(r))

	r.Spec.Jobs = JobsSpec{
		NewJobs: "sometimes",
		Run:     []string{"ci.yml", "ci.yml:*", "../x.yml:a"},
		Known:   []string{"ci.yml:a", "ci.yml:A"},
	}
	err := Validate(r)
	var verr *ValidationError
	require.True(t, errors.As(err, &verr))
	var fields []string
	for _, fe := range verr.Errors {
		fields = append(fields, fe.Field)
	}
	require.Equal(t, []string{"spec.jobs.newJobs", "spec.jobs.run[0]", "spec.jobs.run[1]", "spec.jobs.run[2]", "spec.jobs.known[1]"}, fields)
}

func TestCRDJobsSchema(t *testing.T) {
	var crd map[string]any
	require.NoError(t, yaml.Unmarshal(CRD(), &crd))
	schema := crd["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
	spec := schema["properties"].(map[string]any)["spec"].(map[string]any)["properties"].(map[string]any)
	jobs := spec["jobs"].(map[string]any)["properties"].(map[string]any)
	newJobs := jobs["newJobs"].(map[string]any)
	require.Equal(t, "auto", newJobs["default"])
	require.Equal(t, []any{"auto", "manual"}, newJobs["enum"])
	run := jobs["run"].(map[string]any)["items"].(map[string]any)
	require.Equal(t, jobKeyPattern, run["pattern"])

	status := schema["properties"].(map[string]any)["status"].(map[string]any)["properties"].(map[string]any)
	require.Contains(t, status, "jobs")
	require.Contains(t, status, "newJobs")
}
