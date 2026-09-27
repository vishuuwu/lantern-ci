package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

func newCredsCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "creds",
		Aliases: []string{"credentials"},
		Short:   "Manage GitHub credentials (write-only: secrets are never shown)",
	}
	cmd.AddCommand(newCredsSetCmd(a), newCredsListCmd(a), newCredsDeleteCmd(a))
	return cmd
}

type credsSetFlags struct {
	patStdin       bool
	patFile        string
	appClientID    string
	installationID int64
	privateKeyFile string
}

func newCredsSetCmd(a *app) *cobra.Command {
	var f credsSetFlags
	cmd := &cobra.Command{
		Use:   "set REF (--pat-stdin | --pat-file FILE | --app-client-id ID --installation-id N --private-key-file FILE)",
		Short: "Store or replace a credential",
		Long: "Store a fine-grained PAT or GitHub App credential under REF, referenced by spec.credentialRef.\n" +
			"Secrets are read from stdin or files, never from arguments, so they stay out of shell history.",
		Example: "  lanternctl creds set notetaker-pat --pat-stdin < token.txt\n" +
			"  lanternctl creds set org-app --app-client-id Iv23li... --installation-id 123456 --private-key-file app.pem",
		Args: exactArgs("REF"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cred, err := f.credential(args[0], a.in)
			if err != nil {
				return err
			}
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			if err := a.client().SetCredential(ctx, cred); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "credential/%s set (%s)\n", cred.Ref, cred.Type)
			return nil
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&f.patStdin, "pat-stdin", false, "read a personal access token from stdin")
	fl.StringVar(&f.patFile, "pat-file", "", "read a personal access token from FILE")
	fl.StringVar(&f.appClientID, "app-client-id", "", "GitHub App client ID")
	fl.Int64Var(&f.installationID, "installation-id", 0, "GitHub App installation ID")
	fl.StringVar(&f.privateKeyFile, "private-key-file", "", "GitHub App private key (PEM)")
	return cmd
}

// credential validates the flag combination and reads the secret.
func (f credsSetFlags) credential(ref string, stdin io.Reader) (core.Credential, error) {
	if err := v1alpha1.ValidateCredentialRef(ref); err != nil {
		return core.Credential{}, usageError("invalid REF %q: %v", ref, err)
	}
	isApp := f.appClientID != "" || f.installationID != 0 || f.privateKeyFile != ""
	sources := 0
	for _, set := range []bool{f.patStdin, f.patFile != "", isApp} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		return core.Credential{}, usageError("specify exactly one of --pat-stdin, --pat-file, or the --app-* flags")
	}
	c := core.Credential{Ref: ref}
	switch {
	case f.patStdin:
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && err != io.EOF {
			return c, fmt.Errorf("read token from stdin: %w", err)
		}
		c.Type, c.Token = "pat", strings.TrimSpace(line)
	case f.patFile != "":
		b, err := os.ReadFile(f.patFile)
		if err != nil {
			return c, err
		}
		c.Type, c.Token = "pat", strings.TrimSpace(string(b))
	default:
		if f.appClientID == "" || f.installationID <= 0 || f.privateKeyFile == "" {
			return c, usageError("a GitHub App credential needs --app-client-id, --installation-id and --private-key-file")
		}
		b, err := os.ReadFile(f.privateKeyFile)
		if err != nil {
			return c, err
		}
		if !strings.Contains(string(b), "PRIVATE KEY-----") {
			return c, fmt.Errorf("%s does not look like a PEM private key", f.privateKeyFile)
		}
		c.Type, c.AppClientID, c.InstallationID, c.PrivateKeyPEM = "app", f.appClientID, f.installationID, string(b)
	}
	if c.Type == "pat" && c.Token == "" {
		return c, fmt.Errorf("the token is empty")
	}
	return c, nil
}

func newCredsListCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List stored credential refs",
		Args:  exactArgs(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			refs, err := a.client().ListCredentials(ctx)
			if err != nil {
				return err
			}
			if a.structured() {
				return a.printObject(nonNilSlice(refs))
			}
			if len(refs) == 0 {
				fmt.Fprintln(a.errOut, "No credentials. Add one with `lanternctl creds set REF --pat-stdin`.")
				return nil
			}
			tw := newTabWriter(a.out)
			row(tw, "REF")
			for _, r := range refs {
				row(tw, r)
			}
			return tw.Flush()
		},
	}
}

func newCredsDeleteCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "delete REF",
		Short: "Delete a stored credential",
		Args:  exactArgs("REF"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			if err := a.client().DeleteCredential(ctx, args[0]); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "credential/%s deleted\n", args[0])
			return nil
		},
	}
}
