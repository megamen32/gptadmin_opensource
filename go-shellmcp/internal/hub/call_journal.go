package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/calljournal"
)

// CallJournal comes with a job from a Hub that knows the executor keeps a call
// journal. It says who owns the record and what to write in place of secrets.
type CallJournal struct {
	Scope string `json:"scope"`
	// Secrets maps an environment name to the text the caller wrote there.
	Secrets map[string]string `json:"secrets,omitempty"`
	// Arguments replaces the job's arguments when their values held secrets.
	Arguments map[string]any `json:"arguments,omitempty"`
}

// CallsQuery asks for one page of the call journal. Scope is in HistoryQuery.
type CallsQuery struct {
	IDs        []string `json:"ids,omitempty"`
	Connection string   `json:"connection,omitempty"`
	Session    string   `json:"session,omitempty"`
	Tool       string   `json:"tool,omitempty"`
	Text       string   `json:"text,omitempty"`
	Failed     bool     `json:"failed,omitempty"`
	Since      int64    `json:"since,omitempty"`
	Until      int64    `json:"until,omitempty"`
	Limit      int      `json:"limit"`
	Cursor     string   `json:"cursor,omitempty"`
	// Preview shortens the arguments of every row; 0 returns them as recorded.
	Preview int `json:"preview,omitempty"`
}

type CallRow struct {
	calljournal.Entry
	// State is running, completed, failed or unknown.
	State string `json:"state"`
	// Answer is kept, deleted, or empty when this machine has none.
	Answer string `json:"answer,omitempty"`
}

type CallsPage struct {
	Rows    []CallRow `json:"rows"`
	Next    string    `json:"next,omitempty"`
	Lost    int64     `json:"lost,omitempty"`
	Oldest  int64     `json:"oldest,omitempty"`
	Off     bool      `json:"off,omitempty"`
	Bytes   int64     `json:"bytes,omitempty"`
	Limit   int64     `json:"limit,omitempty"`
	Problem string    `json:"problem,omitempty"`
}

func (c *Client) PostCalls(ctx context.Context, name, id string, page CallsPage) error {
	resp, _, err := c.doJSON(ctx, http.MethodPost, "/queue/"+url.PathEscape(name)+"/history", map[string]any{"id": id, "calls": page})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("calls response HTTP %d", resp.StatusCode)
	}
	return nil
}
