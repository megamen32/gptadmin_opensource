// Package mcpstdio serves one MCP tool over stdin and stdout.
package mcpstdio

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync"
)

// versions are the protocol revisions this server speaks, newest first. The
// first needs no handshake, the others start with initialize.
var versions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const maxLine = 1 << 20

// Tool is the single tool of the server. Call returns the structured result and
// an HTTP-like status; 400 and above mark a failed call.
type Tool struct {
	Name, Version string
	Definition    map[string]any
	Call          func(map[string]any) (map[string]any, int)
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve answers requests until in ends. Calls run side by side, because opening
// a link may take many seconds.
func Serve(in io.Reader, out io.Writer, tool Tool) error {
	var writing sync.Mutex
	var calls sync.WaitGroup
	defer calls.Wait()
	send := func(r response) {
		raw, err := json.Marshal(r)
		if err != nil {
			return
		}
		writing.Lock()
		defer writing.Unlock()
		_, _ = out.Write(append(raw, '\n'))
	}
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 0, 64<<10), maxLine)
	for lines.Scan() {
		line := bytes.TrimSpace(bytes.Clone(lines.Bytes()))
		if len(line) == 0 {
			continue
		}
		var req request
		if json.Unmarshal(line, &req) != nil {
			send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "send one JSON-RPC object per line"}})
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // a notification
		}
		calls.Add(1)
		go func() {
			defer calls.Done()
			result, failed := tool.answer(req)
			send(response{JSONRPC: "2.0", ID: req.ID, Result: result, Error: failed})
		}()
	}
	if err := lines.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return errors.New("a request is longer than 1 MiB")
		}
		return err
	}
	return nil
}

func (t Tool) answer(req request) (any, *rpcError) {
	info := map[string]any{"name": t.Name, "version": t.Version}
	capabilities := map[string]any{"tools": map[string]any{"listChanged": false}}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		version := versions[0]
		if slices.Contains(versions, params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		return map[string]any{"protocolVersion": version, "capabilities": capabilities, "serverInfo": info}, nil
	case "server/discover":
		return map[string]any{"supportedVersions": versions, "capabilities": capabilities, "serverInfo": info}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": []any{t.Definition}}, nil
	case "tools/call":
		return t.call(req.Params)
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

func (t Tool) call(raw json.RawMessage) (any, *rpcError) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if json.Unmarshal(raw, &params) != nil || params.Name != t.Definition["name"] {
		return nil, &rpcError{-32602, "unknown tool; call tools/list"}
	}
	result, status := t.Call(params.Arguments)
	text, err := json.Marshal(result)
	if err != nil {
		return nil, &rpcError{-32603, "result is not serializable"}
	}
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}, "structuredContent": result, "isError": status >= 400}, nil
}
