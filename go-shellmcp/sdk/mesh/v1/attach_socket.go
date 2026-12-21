package mesh

import "github.com/megamen32/gptadmin/go-shellmcp/runtime"

// AttachNodeWithSocket uses the host's MeshD identity without owning the executor.
func AttachNodeWithSocket(executor *runtime.Server, cfg Config, socket string) *Node {
	n := AttachNode(executor, cfg)
	n.socket = socket
	return n
}
