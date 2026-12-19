package hub

import (
	"fmt"
	"strings"
)

// nativeOperationKey maps optional client metadata to the existing durable
// executor journal. An operation ID is never an authorization credential.
func nativeOperationKey(meta, claims map[string]any) (string, error) {
	legacy := firstString(meta, "com.gptadmin/idempotencyKey")
	value, supplied := meta["com.gptadmin/operationID"]
	if !supplied {
		return legacy, nil
	}
	id, ok := value.(string)
	if !ok || id == "" || strings.TrimSpace(id) != id || len(id) > idempotencyKeyMax {
		return "", fmt.Errorf("operationID must be a nonempty string of at most %d bytes without surrounding whitespace", idempotencyKeyMax)
	}
	if raw, supplied := meta["com.gptadmin/idempotencyKey"]; supplied && raw != id {
		return "", fmt.Errorf("operationID and idempotencyKey must agree")
	}
	if firstString(claims, "sub") == "" || firstString(claims, "client_id") == "" || firstString(claims, "connection_id") == "" {
		return "", fmt.Errorf("operationID requires a stable OAuth connection identity")
	}
	return id, nil
}
