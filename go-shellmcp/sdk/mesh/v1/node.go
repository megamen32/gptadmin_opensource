package mesh

import (
	"context"
	"io"

	"github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

type Config = runtime.Config

// Node owns one local executor. Client pairing does not expose the executor to peers.
type Node struct {
	executor *runtime.Server
	socket   string
}

func NewNode(socket string, cfg Config) *Node {
	return &Node{executor: runtime.New(cfg), socket: socket}
}

func (n *Node) Close() error { return n.executor.Close() }

// ServeMCPStdio runs the daemon's local MCP interface on trusted host streams.
func (n *Node) ServeMCPStdio(ctx context.Context, input io.Reader, output io.Writer) error {
	return n.executor.ServeMCPStdio(ctx, input, output)
}

func (n *Node) Pair(ctx context.Context, ticket string) (Connection, []string, error) {
	return Pair(ctx, n.socket, ticket)
}
