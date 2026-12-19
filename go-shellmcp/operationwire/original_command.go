package operationwire

// OriginalCommandCapability is intentionally not advertised by runtime
// clients. It reserves a private durable transport field, not permission to
// dispatch. The field contains the original opaque bytes, not a Hub signature.
const OriginalCommandCapability = "original_command_v1"
const OriginalCommandField = "original_command"

// No legacy executor recognizes this as an executable tool. The actual
// command only travels inside the opaque original bytes.
const OriginalCommandTool = "__gptadmin_original_command_v1"
const OriginalCommandMaxBytes = 16 << 10

func OriginalCommandSizeAllowed(raw []byte) bool {
	return len(raw) <= OriginalCommandMaxBytes
}
