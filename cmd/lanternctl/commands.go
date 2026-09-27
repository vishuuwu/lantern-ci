package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/api/client"
)

// repoTypes are the accepted spellings of the Repository resource type.
var repoTypes = []string{"repositories", "repository", "repos", "repo"}

func checkRepoType(t string) error {
	if !slices.Contains(repoTypes, t) {
		return usageError("unknown resource type %q (supported: repositories, alias repo)", t)
	}
	return nil
}

func completeRepoType(a *app) cobra.CompletionFunc {
	names := completeRepoNames(a, 2)
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return []cobra.Completion{"repositories"}, cobra.ShellCompDirectiveNoFileComp
		}
		return names(cmd, args, toComplete)
	}
}

func newApplyCmd(a *app) *cobra.Command {
	var files []string
	cmd := &cobra.Command{
		Use:   "apply -f FILE|DIR|-",
		Short: "Create or update repositories from YAML",
		Long: "Apply Repository resources from files, directories (*.yaml, *.yml, *.json) or stdin (-).\n" +
			"Multi-document YAML is supported. Valid documents are applied even if others fail.",
		Example: "  lanternctl apply -f notetaker.yaml\n  lanternctl apply -f /etc/lantern/repos.d/\n  cat repo.yaml | lanternctl apply -f -",
		Args:    exactArgs(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(files) == 0 {
				return usageError("-f is required")
			}
			manifests, err := v1alpha1.ReadManifests(files, a.in)
			if err != nil {
				return err
			}
			if len(manifests) == 0 {
				return usageError("no resources found in %v", files)
			}
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			c := a.client()
			failed := 0
			for _, m := range manifests {
				if m.Err == nil {
					resp, err := c.Apply(ctx, m.Repo)
					if err == nil {
						fmt.Fprintf(a.out, "repository/%s %s\n", resp.Repository.Metadata.Name, resp.Result)
						continue
					}
					if errors.Is(err, client.ErrUnavailable) {
						return err // no point trying the rest
					}
					m.Err = err
				}
				failed++
				fmt.Fprintf(a.errOut, "error: %s: %s\n", m.Source, describeError(m.Err, a.socket))
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d resources failed", failed, len(manifests))
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVarP(&files, "filename", "f", nil, "file, directory or - for stdin (repeatable)")
	return cmd
}

func newGetCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:     "get repositories [NAME]",
		Short:   "List repositories or show one",
		Example: "  lanternctl get repos\n  lanternctl get repo notetaker -o yaml",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) < 1 || len(args) > 2 {
				return usageError("usage: lanternctl get repositories [NAME]")
			}
			return checkRepoType(args[0])
		},
		ValidArgsFunction: completeRepoType(a),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			var repos []v1alpha1.Repository
			if len(args) == 2 {
				r, err := a.client().Get(ctx, args[1])
				if err != nil {
					return err
				}
				if a.structured() {
					return a.printObject(r)
				}
				repos = []v1alpha1.Repository{r}
			} else {
				var err error
				if repos, err = a.client().List(ctx); err != nil {
					return err
				}
				slices.SortFunc(repos, func(x, y v1alpha1.Repository) int {
					return strings.Compare(x.Metadata.Name, y.Metadata.Name)
				})
				if a.structured() {
					return a.printObject(repositoryList(repos))
				}
				if len(repos) == 0 {
					fmt.Fprintln(a.errOut, "No repositories found. Onboard one with `lanternctl init repo` and `lanternctl apply -f`.")
					return nil
				}
			}
			renderRepoTable(a.out, repos, a.now(), a.output == outWide)
			return nil
		},
	}
}

// repositoryList mirrors a Kubernetes List so `get -o yaml` output looks
// like `kubectl get -o yaml`.
func repositoryList(items []v1alpha1.Repository) any {
	if items == nil {
		items = []v1alpha1.Repository{}
	}
	return struct {
		APIVersion string                `json:"apiVersion"`
		Kind       string                `json:"kind"`
		Items      []v1alpha1.Repository `json:"items"`
	}{v1alpha1.APIVersion, v1alpha1.KindRepo + "List", items}
}

const describeEventLimit = 20

func newDescribeCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:               "describe repository NAME",
		Short:             "Show a repository's spec, conditions, findings, runners and recent events",
		Args:              repoTypeAndName,
		ValidArgsFunction: completeRepoType(a),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			c := a.client()
			r, err := c.Get(ctx, args[1])
			if err != nil {
				return err
			}
			runners, err := c.Runners(ctx, args[1])
			if err != nil {
				return err
			}
			events, err := c.Events(ctx, args[1], describeEventLimit)
			if err != nil {
				return err
			}
			if a.structured() {
				return a.printObject(r)
			}
			renderDescribe(a.out, r, runners, events, a.now())
			return nil
		},
	}
}

func repoTypeAndName(_ *cobra.Command, args []string) error {
	if len(args) != 2 {
		return usageError("expected a resource type and a name, e.g. `repo NAME`")
	}
	return checkRepoType(args[0])
}

func newDeleteCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:               "delete repository NAME",
		Short:             "Remove a repository from Lantern (running jobs finish; events are kept)",
		Args:              repoTypeAndName,
		ValidArgsFunction: completeRepoType(a),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			if err := a.client().Delete(ctx, args[1]); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "repository/%s deleted\n", args[1])
			return nil
		},
	}
}

func newPreflightCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:               "preflight NAME",
		Short:             "Re-run onboarding checks now and show the result (exit 3 on errors)",
		Args:              exactArgs("NAME"),
		ValidArgsFunction: completeRepoNames(a, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			r, err := a.client().Preflight(ctx, args[0])
			if err != nil {
				return err
			}
			if a.structured() {
				if err := a.printObject(r); err != nil {
					return err
				}
			} else {
				renderPreflight(a.out, r, a.now())
			}
			if n, blocked := hasBlockingErrors(r); blocked {
				return &codedError{code: exitPreflight, err: fmt.Errorf("preflight found %d error(s); repository %s is %s", n, r.Metadata.Name, phase(r))}
			}
			return nil
		},
	}
}

func newCutoverCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "cutover NAME",
		Short: "Point the repository's workflows at Lantern by setting its cutover variable",
		Long: "Sets the repository Actions variable named by spec.cutover.variable to the runner labels.\n" +
			"Workflows using `runs-on: ${{ fromJSON(vars.LANTERN_RUNNER || '\"ubuntu-latest\"') }}` then run on Lantern.",
		Args:              exactArgs("NAME"),
		ValidArgsFunction: completeRepoNames(a, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			c := a.client()
			r, err := c.Get(ctx, args[0])
			if err != nil {
				return err
			}
			if err := c.Cutover(ctx, args[0]); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "repository/%s cut over: set variable %s; workflows reading vars.%s now target Lantern\n",
				args[0], r.Spec.Cutover.Variable, r.Spec.Cutover.Variable)
			return nil
		},
	}
}

func newRollbackCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:               "rollback NAME",
		Short:             "Undo cutover by deleting the repository's cutover variable",
		Args:              exactArgs("NAME"),
		ValidArgsFunction: completeRepoNames(a, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			c := a.client()
			r, err := c.Get(ctx, args[0])
			if err != nil {
				return err
			}
			if err := c.Rollback(ctx, args[0]); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "repository/%s rolled back: deleted variable %s; workflows use their fallback runners\n",
				args[0], r.Spec.Cutover.Variable)
			return nil
		},
	}
}

func newCacheCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{Use: "cache", Short: "Manage warm cache leases"}
	cmd.AddCommand(&cobra.Command{
		Use:               "purge NAME",
		Short:             "Delete all cache leases of a repository (e.g. after cache poisoning)",
		Args:              exactArgs("NAME"),
		ValidArgsFunction: completeRepoNames(a, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			if err := a.client().PurgeCache(ctx, args[0]); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "repository/%s cache purged\n", args[0])
			return nil
		},
	})
	return cmd
}

func newRunnersCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:               "runners [NAME]",
		Short:             "List runners, of all repositories or of one",
		Args:              maxArgs(1),
		ValidArgsFunction: completeRepoNames(a, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			runners, err := a.client().Runners(ctx, name)
			if err != nil {
				return err
			}
			if a.structured() {
				return a.printObject(nonNilSlice(runners))
			}
			if len(runners) == 0 {
				fmt.Fprintln(a.errOut, "No runners.")
				return nil
			}
			renderRunners(a.out, runners, a.now(), a.output == outWide)
			return nil
		},
	}
}

func newEventsCmd(a *app) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:               "events [NAME]",
		Short:             "Show recent events, of all repositories or of one (including deleted ones)",
		Args:              maxArgs(1),
		ValidArgsFunction: completeRepoNames(a, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit <= 0 {
				return usageError("--limit must be positive")
			}
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			events, err := a.client().Events(ctx, name, limit)
			if err != nil {
				return err
			}
			if a.structured() {
				return a.printObject(nonNilSlice(events))
			}
			if len(events) == 0 {
				fmt.Fprintln(a.errOut, "No events.")
				return nil
			}
			renderEvents(a.out, events, a.now(), name == "")
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum number of events to show")
	return cmd
}

func newStatusCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show host facts, resource budget, circuit breakers and warnings",
		Args:  exactArgs(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			st, err := a.client().Status(ctx)
			if err != nil {
				return err
			}
			if a.structured() {
				return a.printObject(st)
			}
			renderStatus(a.out, st, a.now())
			return nil
		},
	}
}

func newCRDCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "crd",
		Short: "Print the Repository CustomResourceDefinition (for kubectl apply)",
		Args:  exactArgs(),
		RunE: func(*cobra.Command, []string) error {
			_, err := a.out.Write(v1alpha1.CRD())
			return err
		},
	}
}

func newVersionCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print client and server versions",
		Args:  exactArgs(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			server := ""
			st, err := a.client().Status(ctx)
			if err == nil {
				server = st.Version
			}
			if a.structured() {
				return a.printObject(map[string]string{"clientVersion": version, "serverVersion": server})
			}
			fmt.Fprintf(a.out, "Client Version: %s\n", version)
			if err != nil {
				fmt.Fprintf(a.out, "Server Version: unavailable (%s)\n", describeError(err, a.socket))
			} else {
				fmt.Fprintf(a.out, "Server Version: %s\n", server)
			}
			return nil
		},
	}
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
