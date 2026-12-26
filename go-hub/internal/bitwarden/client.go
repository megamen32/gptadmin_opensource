package bitwarden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client is the only part of the package with effects: it sends the HTTP
// requests to the identity and API servers. It holds no secrets itself.

const (
	deviceTypeCLI    = "23"
	clientNameCLI    = "cli"
	clientVersion    = "2026.11.2"
	deviceName       = "gptadmin-sync"
	maxResponseBytes = 16 << 20
	requestTimeout   = 30 * time.Second
	maxRedirects     = 3
	formContentType  = "application/x-www-form-urlencoded"
	jsonContentType  = "application/json"
)

var (
	errMissingCredential = errors.New("bitwarden: client id, client secret or device id is missing")
	errMissingToken      = errors.New("bitwarden: no access token")
	errResponseFormat    = errors.New("bitwarden: malformed response")
	errResponseTooLarge  = errors.New("bitwarden: response is larger than the limit")
	errRedirect          = errors.New("bitwarden: redirect to another host refused")
	errCipherID          = errors.New("bitwarden: cipher id is missing")
	errRequest           = errors.New("bitwarden: request failed")
)

// Client talks to a Bitwarden identity server and API server. DeviceID is a
// fixed UUID that identifies this sync to the server.
type Client struct {
	HTTP        *http.Client
	IdentityURL string
	APIURL      string
	DeviceID    string
}

// Token is the access token of a login. It is never printed.
type Token struct {
	value string
}

// String hides the token.
func (Token) String() string { return "bitwarden.Token(redacted)" }

// GoString hides the token.
func (Token) GoString() string { return "bitwarden.Token(redacted)" }

// HTTPError reports a non-2xx answer. It carries the operation and the status
// only, never the response body.
type HTTPError struct {
	Op     string
	Status int
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("bitwarden: %s failed with HTTP status %d", e.Op, e.Status)
}

// Login exchanges an API key (client id and secret) for an access token.
func (c Client) Login(ctx context.Context, clientID, clientSecret string) (Token, error) {
	if clientID == "" || clientSecret == "" || c.DeviceID == "" {
		return Token{}, errMissingCredential
	}
	form := url.Values{
		"grant_type":       {"client_credentials"},
		"scope":            {"api"},
		"client_id":        {clientID},
		"client_secret":    {clientSecret},
		"deviceType":       {deviceTypeCLI},
		"deviceIdentifier": {c.DeviceID},
		"deviceName":       {deviceName},
	}
	body, err := c.do(ctx, "login", http.MethodPost, c.IdentityURL+"/connect/token",
		strings.NewReader(form.Encode()), formContentType, Token{})
	if err != nil {
		return Token{}, err
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return Token{}, errResponseFormat
	}
	return Token{value: out.AccessToken}, nil
}

// Sync reads the account: profile, organisations and every cipher.
func (c Client) Sync(ctx context.Context, tok Token) ([]byte, error) {
	return c.do(ctx, "sync", http.MethodGet, c.APIURL+"/sync?excludeDomains=true", nil, "", tok)
}

// GetCipher reads one cipher as the server holds it.
func (c Client) GetCipher(ctx context.Context, tok Token, id string) ([]byte, error) {
	if id == "" {
		return nil, errCipherID
	}
	return c.do(ctx, "get cipher", http.MethodGet, c.cipherURL(id), nil, "", tok)
}

// PutCipher replaces one cipher with body, a JSON cipher object.
func (c Client) PutCipher(ctx context.Context, tok Token, id string, body []byte) error {
	if id == "" {
		return errCipherID
	}
	_, err := c.do(ctx, "put cipher", http.MethodPut, c.cipherURL(id), strings.NewReader(string(body)), jsonContentType, tok)
	return err
}

func (c Client) cipherURL(id string) string {
	return c.APIURL + "/ciphers/" + url.PathEscape(id)
}

// do sends one request and returns the body, bounded to maxResponseBytes.
// Every request carries the client headers the server requires.
func (c Client) do(ctx context.Context, op, method, target string, body io.Reader, contentType string, tok Token) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, errRequest
	}
	req.Header.Set("Accept", jsonContentType)
	req.Header.Set("Device-Type", deviceTypeCLI)
	req.Header.Set("Bitwarden-Client-Name", clientNameCLI)
	req.Header.Set("Bitwarden-Client-Version", clientVersion)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if tok.value != "" {
		req.Header.Set("Authorization", "Bearer "+tok.value)
	} else if op != "login" {
		return nil, errMissingToken
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, errRequest
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &HTTPError{Op: op, Status: resp.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, errRequest
	}
	if len(raw) > maxResponseBytes {
		return nil, errResponseTooLarge
	}
	return raw, nil
}

// httpClient copies the caller's client, so that the timeout and the redirect
// rule apply without changing the caller's value.
func (c Client) httpClient() *http.Client {
	hc := http.Client{}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	hc.Timeout = requestTimeout
	hc.CheckRedirect = sameOriginRedirect
	return &hc
}

// sameOriginRedirect follows redirects only to the same scheme and host, and
// at most maxRedirects times.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return errRedirect
	}
	first := via[0].URL
	if req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return errRedirect
	}
	return nil
}

// RevisionDate returns the account revision, a number that changes whenever an
// item of the account changes. It is cheaper than a full sync.
func (c Client) RevisionDate(ctx context.Context, tok Token) (int64, error) {
	body, err := c.do(ctx, "revision date", http.MethodGet, c.APIURL+"/accounts/revision-date", nil, "", tok)
	if err != nil {
		return 0, err
	}
	var rev int64
	if err := json.Unmarshal(body, &rev); err != nil || rev <= 0 {
		return 0, errResponseFormat
	}
	return rev, nil
}
