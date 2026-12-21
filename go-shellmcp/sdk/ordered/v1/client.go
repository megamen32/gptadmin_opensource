package ordered

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/security"
)

// Config identifies the trusted executor origin and the active roster entry.
// HTTP is only for direct loopback calls and never enables automatic retries.
type Config struct {
	Origin                    string
	RootCAs                   *x509.CertPool
	Owner, Executor, Subject  string
	Coordinator               string
	RosterVersion             uint64
	LegacyKey, CoordinatorKey ed25519.PrivateKey
}

type Client struct {
	cfg       Config
	transport *http.Transport
}

func NewClient(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, errors.New("expected HTTPS executor origin or HTTP loopback address")
	}
	if cfg.Owner == "" || cfg.Executor == "" || cfg.Subject == "" || cfg.Coordinator == "" || cfg.RosterVersion == 0 ||
		!validKey(cfg.LegacyKey) || !validKey(cfg.CoordinatorKey) || cfg.LegacyKey.Equal(cfg.CoordinatorKey) {
		return nil, errors.New("ordered executor requires pinned identities, roster version and two distinct Ed25519 keys")
	}
	cfg.Origin = u.Scheme + "://" + u.Host
	cfg.LegacyKey = bytes.Clone(cfg.LegacyKey)
	cfg.CoordinatorKey = bytes.Clone(cfg.CoordinatorKey)
	return &Client{cfg: cfg, transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: cfg.RootCAs},
		IdleConnTimeout: 90 * time.Second,
	}}, nil
}

// Operation identifies one immutable command or replacement. Save ID before
// sending. Epoch may start at zero on first contact with an executor.
type Operation struct {
	ID    string `json:"authority_request_id"`
	Epoch uint64 `json:"authority_epoch"`
}

func NewOperation(epoch uint64) Operation {
	var nonce [16]byte
	rand.Read(nonce[:])
	return Operation{ID: "t1_" + strconv.FormatInt(time.Now().Unix(), 10) + "_" + hex.EncodeToString(nonce[:]), Epoch: epoch}
}

type Command struct {
	Cmd     string            `json:"cmd,omitempty"`
	Argv    []string          `json:"argv,omitempty"`
	Stdin   string            `json:"stdin,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	Timeout int               `json:"timeout,omitempty"`
	RunAs   string            `json:"run_as_user,omitempty"`
}

type Replacement struct {
	Path           string `json:"path"`
	ExpectedSHA256 string `json:"expected_sha256"`
	Data           []byte `json:"data_base64"`
}

// Result includes the last operation sent even on transport failure. Close the
// response body when err == nil. Inspect HTTP status and executor outcome;
// transport errors do not establish whether an effect occurred.
type Result struct {
	Operation Operation
	Response  *http.Response
}

func (c *Client) Exec(ctx context.Context, op Operation, cmd Command) (Result, error) {
	return c.send(ctx, op, "/exec", "shell.exec", func(op Operation) ([]byte, error) {
		return json.Marshal(struct {
			Operation
			Command
		}{op, cmd})
	})
}

func (c *Client) Replace(ctx context.Context, op Operation, file Replacement) (Result, error) {
	return c.file(ctx, op, file, "")
}

// CheckReplacement queries the original receipt without attempting the write.
func (c *Client) CheckReplacement(ctx context.Context, op Operation, file Replacement) (Result, error) {
	return c.file(ctx, op, file, "check")
}

func (c *Client) file(ctx context.Context, op Operation, file Replacement, action string) (Result, error) {
	return c.send(ctx, op, "/file/replace-ordered", authority.OrderedFileReplaceRight, func(op Operation) ([]byte, error) {
		return json.Marshal(struct {
			Operation
			Replacement
			Action string `json:"action,omitempty"`
		}{op, file, action})
	})
}

func (cfg Config) signedRequest(ctx context.Context, path, right string, epoch uint64, body []byte) (*http.Request, error) {
	if len(body) > 1<<20 {
		return nil, errors.New("ordered request exceeds executor body limit")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil // No transport-level replay of a signed POST.
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	var random [18]byte
	rand.Read(random[:])
	nonce := security.B64(random[:])
	canonical := security.Canonical(req.Method, req.URL.Path, stamp, nonce, body)
	contact, err := authority.CoordinatorSigningBytes(authority.Attempt{
		Owner: cfg.Owner, Executor: cfg.Executor, Subject: cfg.Subject,
		Coordinator: cfg.Coordinator, Epoch: epoch, Right: right,
	}, cfg.RosterVersion, canonical)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GPTAdmin-Timestamp", stamp)
	req.Header.Set("X-GPTAdmin-Nonce", nonce)
	req.Header.Set("X-GPTAdmin-Signature", security.B64(ed25519.Sign(cfg.LegacyKey, canonical)))
	req.Header.Set("X-GPTAdmin-Coordinator", cfg.Coordinator)
	req.Header.Set("X-GPTAdmin-Coordinator-Signature", security.B64(ed25519.Sign(cfg.CoordinatorKey, contact)))
	return req, nil
}

func (c *Client) send(ctx context.Context, op Operation, path, right string, encode func(Operation) ([]byte, error)) (Result, error) {
	if !strings.HasPrefix(op.ID, "t1_") {
		return Result{Operation: op}, errors.New("expected timed operation ID from NewOperation")
	}
	// At most one correction to the current epoch and one coordinator switch.
	for remaining := 2; ; remaining-- {
		result := Result{Operation: op}
		body, err := encode(op)
		if err != nil {
			return result, err
		}
		req, err := c.cfg.signedRequest(ctx, path, right, op.Epoch, body)
		if err != nil {
			return result, err
		}
		resp, err := c.transport.RoundTrip(req) // Never follow redirects.
		if err != nil {
			return result, err
		}
		result.Response = resp
		if remaining == 0 || resp.StatusCode != http.StatusConflict || resp.Header.Get("Content-Type") != "application/json" ||
			resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 {
			return result, nil
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 128))
		if err != nil {
			resp.Body.Close()
			return Result{Operation: op}, err
		}
		next, ok := staleEpoch(raw, op.Epoch)
		if !ok {
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
			return result, nil
		}
		if err := resp.Body.Close(); err != nil {
			return Result{Operation: op}, err
		}
		op.Epoch = next
	}
}

// Require the complete executor JSON shape; extra fields, duplicate keys and
// other conflicts cannot authorize a replay.
func staleEpoch(raw []byte, current uint64) (uint64, bool) {
	if len(raw) >= 128 {
		return 0, false
	}
	var conflict struct {
		Epoch uint64 `json:"authority_epoch"`
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &conflict) != nil || conflict.Error != "stale coordinator" || conflict.Epoch <= current {
		return 0, false
	}
	exact, _ := json.Marshal(conflict)
	return conflict.Epoch, bytes.Equal(bytes.TrimSpace(raw), exact)
}
