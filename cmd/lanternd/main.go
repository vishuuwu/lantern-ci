// Command lanternd is the Lantern daemon: it registers one GitHub Actions
// runner scale set per onboarded repository and runs every job in a fresh,
// resource-fenced runner container on this host.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// Set at build time: -ldflags "-X main.version=... -X main.commit=... -X main.date=...".
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

const defaultConfigPath = "/etc/lantern/lantern.yaml"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	var configPath string

	root := &cobra.Command{
		Use:           "lanternd",
		Short:         "Lantern self-hosted GitHub Actions runner daemon",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return serve(ctx, configPath)
		},
	}
	root.PersistentFlags().StringVarP(&configPath, "config", "c", envOr("LANTERN_CONFIG", defaultConfigPath),
		"path to lantern.yaml (a missing file means all defaults)")

	configCmd := &cobra.Command{Use: "config", Short: "Inspect the daemon configuration"}
	var asJSON bool
	resolveCmd := &cobra.Command{
		Use:   "resolve",
		Short: "Print the configuration with every default and host-derived value filled in",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := resolveConfig(cmd.Context(), configPath, nil)
			if err != nil {
				return err
			}
			return printResolved(stdout, res, asJSON)
		},
	}
	resolveCmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable output (used by lantern.sh)")
	checkCmd := &cobra.Command{
		Use:   "check",
		Short: "Validate lantern.yaml against this host and print warnings",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := resolveConfig(cmd.Context(), configPath, nil)
			if err != nil {
				return err
			}
			for _, w := range res.warnings {
				fmt.Fprintf(stdout, "warning: %s\n", w)
			}
			fmt.Fprintf(stdout, "config OK (%s)\n", describePath(configPath))
			return nil
		},
	}
	configCmd.AddCommand(resolveCmd, checkCmd)

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print the daemon version",
		Run: func(*cobra.Command, []string) {
			_ = json.NewEncoder(stdout).Encode(map[string]string{"version": version, "commit": commit, "date": date})
		},
	}
	root.AddCommand(configCmd, versionCmd)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)

	if err := root.ExecuteContext(context.Background()); err != nil {
		if errors.Is(err, context.Canceled) {
			return 0
		}
		fmt.Fprintf(stderr, "lanternd: %v\n", err)
		return 1
	}
	return 0
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func describePath(p string) string {
	if _, err := os.Stat(p); err != nil {
		return p + " not found; using defaults"
	}
	return p
}
