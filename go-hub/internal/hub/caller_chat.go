package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// A chat client may name its conversation and account in the metadata of an MCP
// call. This is what the client says, not proof of who it is: no permission,
// task identity or ACL may depend on it. The call log and the Hub's own field
// for a child MCP hold digests of the ids listed in callerChatIDs. The child
// also receives the metadata itself, see clientMeta below.
type callerChat struct {
	Client, Session, SessionSource, Account string
}

type callerChatID struct {
	client, session, account string
}

// openai/*: developers.openai.com/apps-sdk/reference. com.anthropic/session has
// no public specification; claude.ai and Claude Code send it on tools/call.
var callerChatIDs = []callerChatID{
	{client: "chatgpt", session: "openai/session", account: "openai/subject"},
	{client: "claude", session: "com.anthropic/session"},
}

const (
	callerChatHeader       = "X-Gptadmin-Caller-Chat"
	callerChatUnknown      = "unknown"
	callerChatSessionHex   = 32
	callerChatAccountHex   = 16
	callerChatMaxRawLength = 256
)

var callerChatWire = regexp.MustCompile(`^([a-z]{1,16});([0-9a-f]{32})?;([0-9a-f]{16})?$`)

// The digest is unsalted on purpose: a harness that learns the same id in
// another way can compute the same value and match it to its own chat.
func callerChatDigest(meta map[string]any, key string, size int) string {
	raw, ok := meta[key].(string)
	if key == "" || !ok || raw == "" || len(raw) > callerChatMaxRawLength ||
		strings.ContainsFunc(raw, func(c rune) bool { return c < 0x20 || c > 0x7e }) {
		return ""
	}
	return sha256Hex([]byte(key + "\x00" + raw))[:size]
}

// Two clients in one request name nobody.
func callerChatFromMeta(meta map[string]any) callerChat {
	var found callerChat
	for _, id := range callerChatIDs {
		session := callerChatDigest(meta, id.session, callerChatSessionHex)
		account := callerChatDigest(meta, id.account, callerChatAccountHex)
		if session == "" && account == "" {
			continue
		}
		if found.Client != "" {
			return callerChat{}
		}
		found = callerChatOf(id, session, account)
	}
	return found
}

func callerChatOf(id callerChatID, session, account string) callerChat {
	chat := callerChat{Client: id.client, Session: session, Account: account}
	if session != "" {
		chat.SessionSource = id.session
	}
	return chat
}

func (c callerChat) wire() string {
	if c.Client == "" {
		return ""
	}
	return c.Client + ";" + c.Session + ";" + c.Account
}

// parseCallerChat also revalidates persisted and forwarded values: anything
// that this file could not have produced names nobody.
func parseCallerChat(wire string) callerChat {
	parts := callerChatWire.FindStringSubmatch(wire)
	if parts == nil || parts[2] == "" && parts[3] == "" {
		return callerChat{}
	}
	for _, id := range callerChatIDs {
		if id.client == parts[1] && (parts[3] == "" || id.account != "") {
			return callerChatOf(id, parts[2], parts[3])
		}
	}
	return callerChat{}
}

type callerChatKey struct{}
type clientMetaKey struct{}

// The MCP body wins over forwarded headers, also when it names nobody.
func requestWithCallerChat(r *http.Request, params map[string]any) *http.Request {
	chat, meta := callerChatFromMeta(mapValue(params["_meta"])), clientMeta(mapValue(params["_meta"]))
	if len(meta) == 0 && r.Header.Get(nodePeerHopHeader) != "" {
		return r
	}
	ctx := context.WithValue(r.Context(), callerChatKey{}, chat)
	return r.WithContext(context.WithValue(ctx, clientMetaKey{}, meta))
}

const (
	clientMetaHeader = "X-Gptadmin-Client-Meta"
	// One queued job holds the metadata next to its arguments.
	clientMetaMaxBytes = 64 << 10
	// Proxies between nodes commonly refuse a header line over 8 KiB.
	clientMetaMaxHeader = 6 << 10
)

// clientMeta is what a child MCP receives as sent. The Hub is a gateway, so it
// drops only fields that are not the client's to give: the Hub's own ones,
// which executors and children trust, and those that describe a single hop.
func clientMeta(meta map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range meta {
		if strings.Contains(key, "gptadmin/") || strings.HasPrefix(key, "io.modelcontextprotocol/") || key == "progressToken" {
			continue
		}
		out[key] = value
	}
	if raw, err := json.Marshal(out); err != nil || len(raw) > clientMetaMaxBytes {
		return map[string]any{}
	}
	return out
}

func clientMetaFromRequest(r *http.Request) map[string]any {
	if r == nil {
		return nil
	}
	if meta, ok := r.Context().Value(clientMetaKey{}).(map[string]any); ok {
		return meta
	}
	if r.Header.Get(nodePeerHopHeader) == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(r.Header.Get(clientMetaHeader))
	var meta map[string]any
	if err != nil || json.Unmarshal(raw, &meta) != nil {
		return nil
	}
	return clientMeta(meta)
}

// callerHeaders carries the caller to the node that executes the call.
func callerHeaders(r *http.Request, set func(name, value string)) {
	if chat := callerChatFromRequest(r).wire(); chat != "" {
		set(callerChatHeader, chat)
	}
	if meta := clientMetaFromRequest(r); len(meta) > 0 {
		if raw, err := json.Marshal(meta); err == nil && base64.StdEncoding.EncodedLen(len(raw)) <= clientMetaMaxHeader {
			set(clientMetaHeader, base64.StdEncoding.EncodeToString(raw))
		}
	}
}

// A node that forwards a call sends the caller in headers, because the relayed
// body holds only the target, the tool and its arguments.
func callerChatFromRequest(r *http.Request) callerChat {
	if r == nil {
		return callerChat{}
	}
	if chat, ok := r.Context().Value(callerChatKey{}).(callerChat); ok {
		return chat
	}
	if r.Header.Get(nodePeerHopHeader) == "" {
		return callerChat{}
	}
	return parseCallerChat(r.Header.Get(callerChatHeader))
}

// auditClient names who made an audited call. Several OAuth connections can share one
// client registration, so a connection of its own wins over the registration id.
func auditClient(fields map[string]any) string {
	if connection := firstString(fields, "connection_id"); strings.HasPrefix(connection, oauthBindingPrefix) {
		return connection
	}
	if client := firstString(fields, "client_id", "actor", "subject"); client != "" {
		return client
	}
	return "unattributed"
}
