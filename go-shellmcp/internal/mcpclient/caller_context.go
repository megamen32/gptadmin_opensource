package mcpclient

import (
	"maps"
	"strings"
)

// CallerContextField is written only by this executor, unless the child's
// definition sets caller_context to false. See docs/CALLER_CONTEXT.md.
const CallerContextField = "io.gptadmin/caller"

// WithoutCallerContext drops the field from parameters that a client wrote.
func WithoutCallerContext(params map[string]any) map[string]any {
	meta, _ := params["_meta"].(map[string]any)
	if _, forged := meta[CallerContextField]; !forged {
		return params
	}
	params, meta = maps.Clone(params), maps.Clone(meta)
	delete(meta, CallerContextField)
	params["_meta"] = meta
	return params
}

// keepRequestMeta carries the caller's fields over a rebuilt modern _meta
// object. The protocol's own fields describe this executor's hop and stay. Only
// tools/call has metadata that Hub has already cleaned of its own fields.
func keepRequestMeta(method string, from any, to map[string]any) {
	if method != "tools/call" {
		return
	}
	params, _ := from.(map[string]any)
	meta, _ := params["_meta"].(map[string]any)
	for key, value := range meta {
		if !strings.HasPrefix(key, "io.modelcontextprotocol/") {
			to[key] = value
		}
	}
}
