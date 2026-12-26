package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"
)

const maxResourceEventBytes = 64 << 10
const maxResourceErrorBytes = 8 << 10

var errResourceStreamUnsupported = errors.New("mcp subscription method unsupported")

func IsResourceStreamUnsupported(err error) bool {
	return errors.Is(err, errResourceStreamUnsupported)
}

type resourceStreamOfflineError struct{ cause error }

func (e *resourceStreamOfflineError) Error() string { return "mcp subscription connection unavailable" }
func (e *resourceStreamOfflineError) Unwrap() error { return e.cause }

// IsResourceStreamOffline identifies a failed network dial, before any stream
// was opened. A failure after opening remains a delivery gap.
func IsResourceStreamOffline(err error) bool {
	var offline *resourceStreamOfflineError
	return errors.As(err, &offline)
}

func IsResourceStreamForbidden(err error) bool {
	var status *httpStatusError
	return errors.As(err, &status) && status.status == http.StatusForbidden
}

type resourceEventReader struct{ scanner *bufio.Scanner }

func newResourceEventReader(r io.Reader) *resourceEventReader {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), maxResourceEventBytes+1)
	return &resourceEventReader{scanner: scanner}
}

func (r *resourceEventReader) next() ([]byte, error) {
	var data bytes.Buffer
	hasData := false
	for r.scanner.Scan() {
		line := r.scanner.Text()
		if line == "" {
			if hasData {
				return data.Bytes(), nil
			}
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		if field != "data" {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		if data.Len()+len(value)+1 > maxResourceEventBytes {
			return nil, errors.New("mcp subscription event exceeds size limit")
		}
		if hasData {
			data.WriteByte('\n')
		}
		data.WriteString(value)
		hasData = true
	}
	if err := r.scanner.Err(); err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

// openResourceSubscription leaves the response open until its caller cancels
// or closes it. It deliberately does not occupy a tool execution request.
func (s *streamableSession) openResourceSubscription(ctx context.Context, params map[string]any) (io.ReadCloser, int64, error) {
	errLegacy := errors.New("resource listening requires the modern child protocol")
	if childWireFor(s.agent) == wireLegacy {
		return nil, 0, errLegacy
	}
	state, err := s.ensureInitialized(ctx)
	if err != nil {
		return nil, 0, err
	}
	if state.agent.ProtocolVersion != modernProtocolVersion {
		return nil, 0, errLegacy
	}
	id := s.nextID.Add(1)
	payload := rpcRequest{JSONRPC: "2.0", ID: id, Method: "subscriptions/listen", Params: remoteRequestParams("subscriptions/listen", params, state.agent)}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.agent.URL, bytes.NewReader(encoded))
	if err != nil {
		return nil, 0, err
	}
	if err := setRemoteHeadersForRequest(ctx, req, s.agent, state.protocolVersion, s.frozenHeaders, s.oauthResolver); err != nil {
		return nil, 0, err
	}
	setModernRemoteHeaders(req, payload.Method, payload.Params, state.agent)
	if state.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", state.sessionID)
	}
	client := *remoteHTTPClient(s.httpClient)
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		var op *net.OpError
		if ctx.Err() == nil && errors.As(err, &op) && op.Op == "dial" {
			return nil, 0, &resourceStreamOfflineError{cause: err}
		}
		return nil, 0, fmt.Errorf("mcp subscription transport: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, 0, &httpStatusError{status: resp.StatusCode, err: fmt.Errorf("mcp subscription HTTP %d", resp.StatusCode)}
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/event-stream" {
		if err == nil && mediaType == "application/json" && resp.StatusCode == http.StatusOK {
			timer := time.AfterFunc(5*time.Second, func() { _ = resp.Body.Close() })
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResourceErrorBytes+1))
			timer.Stop()
			var reply struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Error   *struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			if readErr == nil && len(data) <= maxResourceErrorBytes && json.Unmarshal(data, &reply) == nil && reply.JSONRPC == "2.0" && reply.Error != nil && reply.Error.Code == -32601 && responseIDMatches(reply.ID, id) {
				resp.Body.Close()
				return nil, 0, errResourceStreamUnsupported
			}
		}
		resp.Body.Close()
		return nil, 0, errors.New("mcp subscription did not return an event stream")
	}
	return resp.Body, id, nil
}
