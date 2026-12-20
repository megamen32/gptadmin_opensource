// Package runtime embeds the existing executor in a GPTAdmin node. Legacy
// standalone shellmcp keeps its existing entrypoint and configuration.
package runtime

import (
	"context"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/server"
)

func DetachedWorkerCLI(ctx context.Context, args []string) (bool, error) {
	return server.DetachedWorkerCLI(ctx, args)
}

type Config = server.Config
type Server = server.Server
type FileStreamSpec = server.FileStreamSpec

func FromEnv() Config        { return server.FromEnv() }
func New(cfg Config) *Server { return server.New(cfg) }
