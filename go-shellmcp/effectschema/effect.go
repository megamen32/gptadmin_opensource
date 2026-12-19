package effectschema

const MetadataKey = "io.gptadmin/effect"

func descriptor(class string) map[string]any {
	return map[string]any{"class": class, "requires_ordered_coordinator": false}
}

// NativeFileTransfer describes the local executor protocol, never permission to
// retry a call. A chunk's idempotence applies only to the same live handle,
// offset and bytes. A commit's transaction is local, not a distributed fence.
func NativeFileTransfer() map[string]any {
	effect := descriptor("unknown")
	effect["actions"] = map[string]any{
		"upload_chunk":   descriptor("idempotent"),
		"upload_status":  descriptor("idempotent"),
		"download_chunk": descriptor("idempotent"),
		"stat":           descriptor("idempotent"),
		"list":           descriptor("idempotent"),
		"upload_commit":  descriptor("transactional"),
	}
	return map[string]any{MetadataKey: effect}
}

// StripNativeHint removes the reserved native declaration from child schemas.
func StripNativeHint(tool map[string]any) map[string]any {
	meta, ok := tool["_meta"].(map[string]any)
	if !ok || meta[MetadataKey] == nil {
		return tool
	}
	out := make(map[string]any, len(tool))
	for k, v := range tool {
		out[k] = v
	}
	clean := make(map[string]any, len(meta))
	for k, v := range meta {
		if k != MetadataKey {
			clean[k] = v
		}
	}
	if len(clean) == 0 {
		delete(out, "_meta")
	} else {
		out["_meta"] = clean
	}
	return out
}
