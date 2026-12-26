package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

type HistoryQuery struct {
	ID       string
	Before   float64
	BeforeID string
	Scope    string
	Limit    int
	// Calls, when set, asks for the call journal instead of task receipts.
	Calls *CallsQuery `json:",omitempty"`
}

type HistoryRow struct {
	Cancelled bool `json:",omitempty"`
	ID        string
	Created   float64
	Done      float64
	Scope     string
	Metadata  json.RawMessage
	Output    TaskResult `json:",omitempty"`
}

func (c *Client) PostHistory(ctx context.Context, name, id string, rows []HistoryRow, failed bool) error {
	resp, _, err := c.doJSON(ctx, http.MethodPost, "/queue/"+url.PathEscape(name)+"/history", map[string]any{"id": id, "rows": rows, "failed": failed})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("history response HTTP %d", resp.StatusCode)
	}
	return nil
}
