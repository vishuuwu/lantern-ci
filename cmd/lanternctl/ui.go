package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

func newUICmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "ui",
		Aliases: []string{"console"},
		Short:   "Web console: print its address and sign-in key",
	}
	cmd.AddCommand(newUIKeyCmd(a), newUIURLCmd(a))
	return cmd
}

func newUIKeyCmd(a *app) *cobra.Command {
	var rotate bool
	cmd := &cobra.Command{
		Use:   "key [--rotate]",
		Short: "Print the console sign-in key (--rotate replaces it and signs everyone out)",
		Long: "Print the API key used to sign in to the web console, or to call its /api with\n" +
			"`Authorization: Bearer <key>`. --rotate replaces the key: every browser session\n" +
			"and script using the old key is signed out.",
		Args: exactArgs(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			c := a.client()
			var (
				key string
				err error
			)
			if rotate {
				key, err = c.RotateConsoleKey(ctx)
			} else {
				key, err = c.ConsoleKey(ctx)
			}
			if err != nil {
				return err
			}
			if a.structured() {
				return a.printObject(map[string]string{"key": key})
			}
			fmt.Fprintln(a.out, key)
			if rotate {
				fmt.Fprintln(a.errOut, "console key rotated; existing console sessions are signed out")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&rotate, "rotate", false, "replace the key, signing out every session")
	return cmd
}

func newUIURLCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "url",
		Short: "Print the web console's address",
		Args:  exactArgs(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := a.ctx(cmd)
			defer cancel()
			st, err := a.client().Status(ctx)
			if err != nil {
				return err
			}
			if st.ConsoleURL == "" {
				return errors.New("the web console is disabled (console.addr is off in lantern.yaml, or it failed to start; see the lanternd log)")
			}
			if a.structured() {
				return a.printObject(map[string]string{"url": st.ConsoleURL})
			}
			fmt.Fprintln(a.out, st.ConsoleURL)
			return nil
		},
	}
}
