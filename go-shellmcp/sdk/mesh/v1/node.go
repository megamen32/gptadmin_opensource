package mesh

import (
	"context"
	"io"
	"slices"

	"github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

type Config = runtime.Config

// Node owns one local executor. Client pairing does not expose the executor to peers.
type Node struct {
	executor *runtime.Server
	socket   string
	access   *directAccess
	borrowed bool
}

func NewNode(socket string, cfg Config) *Node {
	n := AttachNode(runtime.New(cfg), cfg)
	n.socket, n.borrowed = socket, false
	return n
}

// AttachNode borrows an existing executor and its configured filesystem ceiling.
func AttachNode(executor *runtime.Server, cfg Config) *Node {
	return &Node{executor: executor, borrowed: true, access: &directAccess{
		roots: slices.Clone(cfg.InspectRoots), grants: make(map[directKey]*installation),
	}}
}

// Detach invalidates every installation without taking ownership of the executor.
func (n *Node) Detach() { n.access.close() }

func (n *Node) Close() error {
	n.Detach()
	if n.borrowed {
		return nil
	}
	return n.executor.Close()
}

// ServeMCPStdio runs the daemon's local MCP interface on trusted host streams.
func (n *Node) ServeMCPStdio(ctx context.Context, input io.Reader, output io.Writer) error {
	return n.executor.ServeMCPStdio(ctx, input, output)
}

func (n *Node) Pair(ctx context.Context, ticket string) (Connection, []string, error) {
	return Pair(ctx, n.socket, ticket)
}
