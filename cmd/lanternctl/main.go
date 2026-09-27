// Command lanternctl manages a Lantern daemon (lanternd) over its unix
// socket with kubectl-like verbs: apply, get, describe, delete and friends.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/fastcode/lantern/internal/api/client"
)

// Exit codes.
const (
	exitOK        = 0
	exitError     = 1
	exitUsage     = 2
	exitPreflight = 3
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := &app{in: stdin, out: stdout, errOut: stderr, getenv: os.Getenv}
	cmd := newRootCmd(a)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return exitOK
	}
	fmt.Fprintln(stderr, "error: "+describeError(err, a.socket))
	return exitCode(err)
}

// codedError carries a specific process exit code.
type codedError struct {
	code int
	err  error
}

func (e *codedError) Error() string { return e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

func usageError(format string, args ...any) error {
	return &codedError{code: exitUsage, err: fmt.Errorf(format, args...)}
}

func exitCode(err error) int {
	var ce *codedError
	if errors.As(err, &ce) {
		return ce.code
	}
	// cobra reports unknown commands without a typed error.
	if strings.HasPrefix(err.Error(), "unknown command") || strings.HasPrefix(err.Error(), "unknown flag") {
		return exitUsage
	}
	return exitError
}

// describeError turns transport and API errors into actionable messages.
func describeError(err error, socket string) string {
	var apiErr *client.APIError
	switch {
	case errors.Is(err, client.ErrUnavailable) && errors.Is(err, fs.ErrPermission):
		return fmt.Sprintf("permission denied on %s: add your user to the socket's group (see `ls -l %s`) or run as root", socket, socket)
	case errors.Is(err, client.ErrUnavailable):
		return fmt.Sprintf("cannot connect to lanternd at %s: is lanternd running? try `lantern.sh status`", socket)
	case errors.As(err, &apiErr) && len(apiErr.Details) > 0:
		var b strings.Builder
		b.WriteString("the server rejected the resource:")
		for _, d := range apiErr.Details {
			b.WriteString("\n  - " + d.Error())
		}
		return b.String()
	}
	return err.Error()
}
