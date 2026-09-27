//go:build tools

// Package tools pins module dependencies that are imported by packages under
// active parallel development, so `go mod tidy` does not drop them.
package tools

import (
	_ "github.com/actions/scaleset"
	_ "github.com/actions/scaleset/listener"
	_ "github.com/docker/docker/client"
	_ "github.com/golang-jwt/jwt/v5"
	_ "github.com/prometheus/client_golang/prometheus"
	_ "github.com/rhysd/actionlint"
	_ "github.com/spf13/cobra"
	_ "github.com/stretchr/testify/require"
	_ "golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
	_ "sigs.k8s.io/yaml"
)
