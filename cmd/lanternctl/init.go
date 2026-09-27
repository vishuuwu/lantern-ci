package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/template"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"github.com/fastcode/lantern/api/v1alpha1"
)

func newInitCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{Use: "init", Short: "Generate starter resources"}
	var (
		github, credential, profile string
		labels                      []string
	)
	repoCmd := &cobra.Command{
		Use:   "repo NAME --github OWNER/NAME --credential REF",
		Short: "Print a commented starter Repository YAML",
		Example: "  lanternctl init repo notetaker --github acme/notetaker --credential notetaker-pat \\\n" +
			"      --labels self-hosted,notetaker-ci > notetaker.yaml",
		Args: exactArgs("NAME"),
		RunE: func(_ *cobra.Command, args []string) error {
			r := v1alpha1.Repository{
				Metadata: v1alpha1.ObjectMeta{Name: args[0]},
				Spec: v1alpha1.RepositorySpec{
					GitHub: github, CredentialRef: credential, Labels: labels, Profile: profile,
				},
			}
			v1alpha1.Default(&r, v1alpha1.Defaults{})
			if err := v1alpha1.Validate(r); err != nil {
				var verr *v1alpha1.ValidationError
				if errors.As(err, &verr) {
					msgs := make([]string, len(verr.Errors))
					for i, fe := range verr.Errors {
						msgs[i] = "  - " + fe.Error()
					}
					return usageError("invalid flags:\n%s", strings.Join(msgs, "\n"))
				}
				return usageError("%v", err)
			}
			return starterTemplate.Execute(a.out, r)
		},
	}
	fl := repoCmd.Flags()
	fl.StringVar(&github, "github", "", "GitHub repository as OWNER/NAME (required)")
	fl.StringVar(&credential, "credential", "", "credential ref stored with `lanternctl creds set` (required)")
	fl.StringSliceVar(&labels, "labels", nil, "runner labels the workflows use in runs-on (default self-hosted,lantern)")
	fl.StringVar(&profile, "profile", "", "resource profile from lantern.yaml (default \"default\")")
	cmd.AddCommand(repoCmd)
	return cmd
}

// yamlString renders s as a YAML scalar that reads back as the same string,
// quoting only when needed (e.g. "123", "true", "null").
func yamlString(s string) string {
	var v map[string]any
	if yaml.Unmarshal([]byte("v: "+s), &v) == nil && v["v"] == s {
		return s
	}
	return strconv.Quote(s)
}

func yamlList(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = yamlString(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

var starterTemplate = template.Must(template.New("repo").Funcs(template.FuncMap{
	"str": yamlString, "list": yamlList,
}).Parse(fmt.Sprintf(`apiVersion: {{ .APIVersion }}
kind: {{ .Kind }}
metadata:
  name: {{ str .Metadata.Name }}
spec:
  # GitHub repository as owner/name.
  github: {{ str .Spec.GitHub }}
  # Credential stored with: lanternctl creds set {{ .Spec.CredentialRef }} --pat-stdin
  credentialRef: {{ str .Spec.CredentialRef }}
  # Jobs whose runs-on labels are all in this list run on Lantern. Use the
  # labels your workflows already target; never GitHub-hosted ones like ubuntu-latest.
  labels: {{ list .Spec.Labels }}
  # Resource profile from lantern.yaml (e.g. light, default, heavy).
  profile: {{ str .Spec.Profile }}
  # Cap on concurrent jobs for this repository; 0 uses the daemon default.
  # maxConcurrentJobs: 8
  # Fork pull requests: %[1]s | %[2]s | %[3]s.
  forkPolicy: {{ .Spec.ForkPolicy }}
  # Jobs intentionally served elsewhere (e.g. deploys): "<workflow>.yml:<job-id>" or "<workflow>.yml:*".
  # ignoreJobs: ["deploy.yml:*"]
  # Warm caches (inner docker layers, package caches) leased per job.
  # cache:
  #   maxLeases: 4
  #   maxBytes: 40Gi
  canary:
    # %[4]s: the first real job proves the setup; %[5]s: run spec.canary.workflow via workflow_dispatch.
    mode: {{ .Spec.Canary.Mode }}
  cutover:
    # Repo variable set by 'lanternctl cutover' for workflows using
    # runs-on: ${{"{{"}} vars.{{ .Spec.Cutover.Variable }} || 'ubuntu-latest' {{"}}"}}
    variable: {{ .Spec.Cutover.Variable }}
`, v1alpha1.ForkPolicyDeny, v1alpha1.ForkPolicyRequireApproval, v1alpha1.ForkPolicyAllow,
	v1alpha1.CanaryPassive, v1alpha1.CanaryDispatch)))
