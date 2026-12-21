//go:build !linux

package main

import (
	"context"
	"errors"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func startDirect(context.Context, *shell.Server, shell.Config, string, string, string) (func(), error) {
	return nil, errors.New("direct MCP host requires Linux Unix peer credentials")
}
