package sdk

import (
	"context"
	"errors"
	"strings"

	operation "github.com/megamen32/gptadmin/go-shellmcp/sdk/operation/v1"
)

// CallOperation dispatches one prepared native operation through this client's
// current MCP session. The selector comes from independent provisioning. Leave
// approvalID empty unless an approval was explicitly obtained for this call.
func (c *Client) CallOperation(ctx context.Context, op operation.Operation, selector, approvalID string) (map[string]any, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.client == nil {
		return nil, ErrClosed
	}
	return op.Dispatch(ctx, selector, approvalID, func(ctx context.Context, params map[string]any) (map[string]any, error) {
		return c.client.Request(ctx, c.agent, "tools/call", params)
	})
}

// VerifyOperation is the read-only verifier for journal.Check(ctx, ref,
// client.VerifyOperation). Use the authenticated native shell endpoint that
// accepted the original. Even a missing receipt never authorizes a retry.
func (c *Client) VerifyOperation(ctx context.Context, ref operation.Ref) (operation.Outcome, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.client == nil {
		return operation.Unknown, ErrClosed
	}
	if strings.TrimSpace(strings.TrimPrefix(c.agent.Headers["Authorization"], "Bearer ")) == "" {
		return operation.Unknown, errors.New("operation receipt requires an authenticated MCP client")
	}
	uri := ref.ReceiptURI()
	result, err := c.client.Request(ctx, c.agent, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return operation.Unknown, err
	}
	for key, value := range result {
		switch key {
		case "contents", "_meta":
		case "resultType":
			if value != "complete" {
				return operation.Unknown, nil
			}
		case "ttlMs":
			if value != float64(0) {
				return operation.Unknown, nil
			}
		case "cacheScope":
			if value != "private" {
				return operation.Unknown, nil
			}
		default:
			return operation.Unknown, nil
		}
	}
	contents, _ := result["contents"].([]any)
	if len(contents) != 1 {
		return operation.Unknown, nil
	}
	item, _ := contents[0].(map[string]any)
	if len(item) != 3 || item["uri"] != uri || item["mimeType"] != "text/plain" || item["text"] != "terminal" {
		return operation.Unknown, nil
	}
	return operation.Terminal, nil
}
