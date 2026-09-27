package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"time"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"github.com/fastcode/lantern/internal/api/client"
)

const socketEnv = "LANTERN_SOCKET"

// Output formats accepted by -o.
const (
	outTable = "table"
	outWide  = "wide"
	outYAML  = "yaml"
	outJSON  = "json"
)

var outputFormats = []string{outTable, outWide, outYAML, outJSON}

// app holds global flags and I/O so commands are testable without globals.
type app struct {
	in          io.Reader
	out, errOut io.Writer
	getenv      func(string) string
	now         func() time.Time

	socket  string
	output  string
	timeout time.Duration
}

func newRootCmd(a *app) *cobra.Command {
	if a.now == nil {
		a.now = time.Now
	}
	defaultSocket := a.getenv(socketEnv)
	if defaultSocket == "" {
		defaultSocket = client.DefaultSocket
	}
	root := &cobra.Command{
		Use:           "lanternctl",
		Short:         "Manage Lantern, the self-hosted GitHub Actions runner service",
		Long:          "lanternctl talks to lanternd over its unix socket to onboard repositories and inspect runners.",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if !slices.Contains(outputFormats, a.output) {
				return usageError("unknown output format %q (want one of %v)", a.output, outputFormats)
			}
			return nil
		},
	}
	root.SetIn(a.in)
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError("%v", err) })
	pf := root.PersistentFlags()
	pf.StringVar(&a.socket, "socket", defaultSocket, "lanternd control socket (env "+socketEnv+")")
	pf.StringVarP(&a.output, "output", "o", outTable, "output format: table|wide|yaml|json")
	pf.DurationVar(&a.timeout, "timeout", 5*time.Minute, "timeout for each request to lanternd")
	_ = root.RegisterFlagCompletionFunc("output", cobra.FixedCompletions(outputFormats, cobra.ShellCompDirectiveNoFileComp))

	root.AddCommand(
		newApplyCmd(a),
		newGetCmd(a),
		newDescribeCmd(a),
		newDeleteCmd(a),
		newPreflightCmd(a),
		newCutoverCmd(a),
		newRollbackCmd(a),
		newCacheCmd(a),
		newRunnersCmd(a),
		newEventsCmd(a),
		newStatusCmd(a),
		newCredsCmd(a),
		newUICmd(a),
		newCRDCmd(a),
		newInitCmd(a),
		newVersionCmd(a),
	)
	return root
}

func (a *app) client() *client.Client { return client.New(a.socket) }

// ctx bounds one command's requests by --timeout.
func (a *app) ctx(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	return context.WithTimeout(cmd.Context(), a.timeout)
}

// structured reports whether -o asks for machine-readable output.
func (a *app) structured() bool { return a.output == outYAML || a.output == outJSON }

// printObject writes v as YAML or JSON according to -o.
func (a *app) printObject(v any) error {
	if a.output == outJSON {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	b, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	_, err = a.out.Write(b)
	return err
}

// exactArgs is cobra.ExactArgs with a usage exit code and named arguments.
func exactArgs(names ...string) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) != len(names) {
			return usageError("expected %d argument(s) %v, got %d", len(names), names, len(args))
		}
		return nil
	}
}

func maxArgs(n int) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) > n {
			return usageError("expected at most %d argument(s), got %d", n, len(args))
		}
		return nil
	}
}

// completeRepoNames completes repository names from the daemon, silently
// offering nothing when it is unreachable.
func completeRepoNames(a *app, maxPositional int) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if len(args) >= maxPositional {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Second)
		defer cancel()
		repos, err := a.client().List(ctx)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		names := make([]cobra.Completion, 0, len(repos))
		for _, r := range repos {
			names = append(names, r.Metadata.Name)
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
}
