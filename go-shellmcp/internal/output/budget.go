package output

const (
	// DefaultInlineTailBytes is the per-agent ShellMCP inline stdout/stderr budget.
	// Larger command output is still spooled to disk and referenced by path.
	DefaultInlineTailBytes int64 = 64 * 1024
	// MaximumInlineTailBytes is the per-stream safety ceiling within the node memory budget.
	MaximumInlineTailBytes int64 = 64 << 20
	// DefaultChildResponseBytes bounds a remote child response before decoding.
	DefaultChildResponseBytes int64 = 64 << 20
)
