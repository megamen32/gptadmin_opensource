// Package sdk exposes the daemon's MCP client for Go embedders. It does not
// implement a second MCP protocol or change daemon access policy.
package sdk

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"sync"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
)

// APIMajor identifies this Go API contract, not the negotiated MCP protocol.
const APIMajor = 1

const streamRef = "bezhands-sdk"

// ErrClosed reports a call attempted after closing the client.
var ErrClosed = errors.New("bezhands sdk: client closed")

// ClientConfig is supplied by the embedding program, never by model output.
// Endpoint must be the full MCP URL. Plain HTTP is allowed only on loopback.
type ClientConfig struct {
	Endpoint    string
	BearerToken string
}

// Client owns one MCP session to a configured endpoint.
type Client struct {
	mu     sync.RWMutex
	client *mcpclient.Client
	agent  supervisor.Agent
}

// NewClient configures a client without making any network request.
func NewClient(cfg ClientConfig) (*Client, error) {
	endpoint, err := endpointURL(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	if cfg.BearerToken != "" {
		headers["Authorization"] = "Bearer " + cfg.BearerToken
	}
	return &Client{
		client: mcpclient.New(),
		// AdminAttached uses literal headers and freezes redirect/session replay
		// behavior. Do not select stateless sharing, which can reissue a call.
		agent: supervisor.Agent{Ref: streamRef, Enabled: true, Transport: "streamable-http", URL: endpoint, Headers: headers, AdminAttached: true},
	}, nil
}

func endpointURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return "", errors.New("bezhands sdk: invalid MCP endpoint")
	}
	switch u.Scheme {
	case "https":
	case "http":
		ip, e := netip.ParseAddr(u.Hostname())
		if e != nil || !ip.IsLoopback() {
			return "", errors.New("bezhands sdk: MCP endpoint requires HTTPS outside loopback")
		}
	default:
		return "", errors.New("bezhands sdk: unsupported MCP endpoint scheme")
	}
	if strings.TrimSpace(u.Path) == "" {
		return "", errors.New("bezhands sdk: MCP endpoint must include a path")
	}
	return u.String(), nil
}

// ListTools returns the daemon's standard MCP tool descriptions.
func (c *Client) ListTools(ctx context.Context) ([]map[string]any, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.client == nil {
		return nil, ErrClosed
	}
	return c.client.ListTools(ctx, c.agent)
}

// CallTool issues one request. A transport failure does not establish that the
// operation failed to execute; the caller must not blindly retry it.
func (c *Client) CallTool(ctx context.Context, name string, arguments map[string]any) (map[string]any, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.client == nil {
		return nil, ErrClosed
	}
	return c.client.CallTool(ctx, c.agent, name, arguments)
}

// Close closes the session and prevents further calls. It is idempotent.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == nil {
		return nil
	}
	client := c.client
	c.client = nil
	return client.Close(streamRef)
}
