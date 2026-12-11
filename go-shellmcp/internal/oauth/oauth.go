// Package oauth implements the small outbound OAuth client used by remote
// child MCP connections. It deliberately owns no MCP or supervisor state:
// the ShellMCP server supplies a child ref, URL and OAuth configuration.
package oauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stateTTL       = 10 * time.Minute
	maxStateItems  = 32
	maxStoreBytes  = 256 << 10
	maxHTTPBody    = 256 << 10
	refreshSkew    = 30 * time.Second
	maxStringBytes = 4096
)

// Config is the non-secret per-child OAuth policy. Public clients never carry
// a client secret. Resource and RedirectURI are operator supplied overrides;
// when empty they are discovered or derived from the ShellMCP base URL.
type Config struct {
	Enabled     bool   `json:"enabled,omitempty"`
	Resource    string `json:"resource,omitempty"`
	RedirectURI string `json:"redirect_uri,omitempty"`
	Scope       string `json:"scope,omitempty"`
	ClientName  string `json:"client_name,omitempty"`
}

type StartResult struct {
	AuthorizationURL string `json:"authorization_url"`
	State            string `json:"state"`
	ExpiresAt        int64  `json:"expires_at"`
	Resource         string `json:"resource"`
}

// Status contains no credential material.
type Status struct {
	State            string `json:"state"`
	Scope            string `json:"scope,omitempty"`
	ExpiresAt        int64  `json:"expires_at,omitempty"`
	RefreshExpiresAt int64  `json:"refresh_expires_at,omitempty"`
	PendingExpiresAt int64  `json:"pending_expires_at,omitempty"`
}

// AuthRequiredError is intentionally stable for diagnostics and callers. It
// never contains a token, endpoint response or authorization code.
type AuthRequiredError struct{ Ref string }

func (e *AuthRequiredError) Error() string {
	if e == nil || e.Ref == "" {
		return "auth_required: child MCP requires OAuth authorization"
	}
	return fmt.Sprintf("auth_required: child MCP %q requires OAuth authorization", e.Ref)
}

func IsAuthRequired(err error) bool {
	var target *AuthRequiredError
	return errors.As(err, &target)
}

type clientRecord struct {
	ClientID         string `json:"client_id"`
	Issuer           string `json:"issuer"`
	AuthorizationURL string `json:"authorization_endpoint"`
	TokenURL         string `json:"token_endpoint"`
	RedirectURI      string `json:"redirect_uri"`
	Resource         string `json:"resource"`
	RegisteredAt     int64  `json:"registered_at"`
}

type tokenRecord struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	TokenType        string `json:"token_type,omitempty"`
	ClientID         string `json:"client_id"`
	Issuer           string `json:"issuer"`
	TokenURL         string `json:"token_endpoint"`
	Resource         string `json:"resource"`
	Scope            string `json:"scope,omitempty"`
	ExpiresAt        int64  `json:"expires_at,omitempty"`
	RefreshExpiresAt int64  `json:"refresh_expires_at,omitempty"`
	ObtainedAt       int64  `json:"obtained_at"`
}

type pendingState struct {
	Ref              string `json:"ref"`
	CodeVerifier     string `json:"code_verifier"`
	ClientID         string `json:"client_id"`
	Issuer           string `json:"issuer"`
	AuthorizationURL string `json:"authorization_endpoint"`
	TokenURL         string `json:"token_endpoint"`
	RedirectURI      string `json:"redirect_uri"`
	Resource         string `json:"resource"`
	Scope            string `json:"scope,omitempty"`
	CreatedAt        int64  `json:"created_at"`
	ExpiresAt        int64  `json:"expires_at"`
}

type storeState struct {
	Clients      map[string]clientRecord          `json:"clients,omitempty"`
	Tokens       map[string]tokenRecord           `json:"tokens,omitempty"`
	Pending      map[string]pendingState          `json:"pending,omitempty"`
	Headers      map[string]headerCredential      `json:"headers,omitempty"`
	Environments map[string]environmentCredential `json:"environments,omitempty"`
}

// Manager keeps child credentials in a private file separate from the MCP registry.
type Manager struct {
	mu           sync.Mutex
	refreshMu    sync.Mutex
	path         string
	callbackBase string
	httpClient   *http.Client
	state        storeState
	loaded       bool
	loadErr      error
}

func New(path, callbackBase string, client *http.Client) *Manager {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	} else {
		copy := *client
		if copy.Timeout <= 0 {
			copy.Timeout = 30 * time.Second
		}
		client = &copy
	}
	if client.CheckRedirect == nil {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &Manager{
		path:         path,
		callbackBase: strings.TrimRight(strings.TrimSpace(callbackBase), "/"),
		httpClient:   client,
		state:        storeState{Clients: map[string]clientRecord{}, Tokens: map[string]tokenRecord{}, Pending: map[string]pendingState{}},
	}
}

// StorePath puts credentials beside the configured MCP registry, never in
// the registry JSON itself. An empty config path intentionally means memory
// only and is useful for tests and queue-only ephemeral nodes.
func StorePath(mcpConfig string) string {
	mcpConfig = strings.TrimSpace(mcpConfig)
	if mcpConfig == "" {
		return ""
	}
	if info, err := os.Stat(mcpConfig); err == nil && info.IsDir() {
		return filepath.Join(mcpConfig, "mcp-oauth-state.json")
	}
	return filepath.Join(filepath.Dir(mcpConfig), "mcp-oauth-state.json")
}

func (m *Manager) loadLocked() error {
	if m.loaded {
		return m.loadErr
	}
	m.loaded = true
	if m.path == "" {
		return nil
	}
	info, err := os.Stat(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		m.loadErr = fmt.Errorf("load OAuth state: %w", err)
		return m.loadErr
	}
	if info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		m.loadErr = errors.New("OAuth state file must be a private regular file")
		return m.loadErr
	}
	raw, err := os.ReadFile(m.path)
	if err != nil {
		m.loadErr = fmt.Errorf("read OAuth state: %w", err)
		return m.loadErr
	}
	if len(raw) > maxStoreBytes {
		m.loadErr = errors.New("OAuth state file is too large")
		return m.loadErr
	}
	var decoded storeState
	if err := json.Unmarshal(raw, &decoded); err != nil {
		m.loadErr = fmt.Errorf("decode OAuth state: %w", err)
		return m.loadErr
	}
	if decoded.Clients == nil {
		decoded.Clients = map[string]clientRecord{}
	}
	if decoded.Tokens == nil {
		decoded.Tokens = map[string]tokenRecord{}
	}
	if decoded.Pending == nil {
		decoded.Pending = map[string]pendingState{}
	}
	m.state = decoded
	return nil
}

func (m *Manager) saveLocked() error {
	if m.path == "" {
		return nil
	}
	raw, err := json.Marshal(m.state)
	if err != nil {
		return fmt.Errorf("encode OAuth state: %w", err)
	}
	if len(raw) > maxStoreBytes {
		return errors.New("OAuth state exceeds storage limit")
	}
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create OAuth state directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".mcp-oauth-state-*")
	if err != nil {
		return fmt.Errorf("create OAuth state temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("protect OAuth state temporary file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write OAuth state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync OAuth state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close OAuth state: %w", err)
	}
	if err := os.Rename(tmpPath, m.path); err != nil {
		return fmt.Errorf("replace OAuth state: %w", err)
	}
	return nil
}

func randomString(bytesN int) (string, error) {
	b := make([]byte, bytesN)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func validString(value string) bool {
	return strings.TrimSpace(value) != "" && len([]byte(value)) <= maxStringBytes
}

func validHTTPURL(raw string, allowLoopbackHTTP bool) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Hostname() == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if !allowLoopbackHTTP || u.Scheme != "http" {
		return false
	}
	ip := u.Hostname()
	return ip == "localhost" || ip == "127.0.0.1" || ip == "::1"
}

func validateRedirect(raw string) error {
	if !validHTTPURL(raw, true) {
		return errors.New("OAuth redirect_uri must be HTTPS or loopback HTTP without credentials")
	}
	u, _ := url.Parse(raw)
	if u.RawQuery != "" {
		return errors.New("OAuth redirect_uri must not contain a query")
	}
	return nil
}

func (m *Manager) redirectURI(cfg Config) (string, error) {
	redirect := strings.TrimSpace(cfg.RedirectURI)
	if redirect == "" {
		redirect = m.callbackBase + "/mcp/oauth/callback"
	}
	if err := validateRedirect(redirect); err != nil {
		return "", err
	}
	return redirect, nil
}

type protectedMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

type authorizationMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

func metadataURL(resource string) string {
	u, err := url.Parse(resource)
	if err != nil {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/") + "/.well-known/oauth-protected-resource"
	return u.String()
}

func authorizationMetadataURL(issuer string) string {
	u, err := url.Parse(strings.TrimRight(issuer, "/"))
	if err != nil {
		return ""
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/.well-known/oauth-authorization-server"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func resourceMetadataURL(header string) string {
	lower := strings.ToLower(header)
	marker := "resource_metadata="
	pos := strings.Index(lower, marker)
	if pos < 0 {
		return ""
	}
	value := strings.TrimSpace(header[pos+len(marker):])
	if strings.HasPrefix(value, "\"") {
		end := 1
		for end < len(value) {
			if value[end] == '"' && value[end-1] != '\\' {
				break
			}
			end++
		}
		if end >= len(value) {
			return ""
		}
		decoded, err := strconv.Unquote(value[:end+1])
		if err != nil {
			return ""
		}
		return decoded
	}
	return strings.Trim(value, ", ")
}

func (m *Manager) getJSON(ctx context.Context, target string, dst any) (int, http.Header, error) {
	if !validHTTPURL(target, true) {
		return 0, nil, errors.New("OAuth metadata endpoint must use HTTPS")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("OAuth metadata request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBody+1))
	if err != nil {
		return resp.StatusCode, resp.Header, err
	}
	if len(body) > maxHTTPBody {
		return resp.StatusCode, resp.Header, errors.New("OAuth metadata response is too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, resp.Header, fmt.Errorf("OAuth metadata endpoint returned HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return resp.StatusCode, resp.Header, fmt.Errorf("decode OAuth metadata: %w", err)
	}
	return resp.StatusCode, resp.Header, nil
}

func (m *Manager) discover(ctx context.Context, resource string) (protectedMetadata, authorizationMetadata, error) {
	if !validHTTPURL(resource, true) {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth resource must use HTTPS")
	}
	resourceURL := metadataURL(resource)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, resource, nil)
	if err != nil {
		return protectedMetadata{}, authorizationMetadata{}, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := m.httpClient.Do(request)
	if err != nil {
		return protectedMetadata{}, authorizationMetadata{}, fmt.Errorf("OAuth resource probe failed: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxHTTPBody))
	metadataFromHeader := resourceMetadataURL(response.Header.Get("WWW-Authenticate"))
	_ = response.Body.Close()
	if metadataFromHeader != "" {
		resourceURL = metadataFromHeader
	}
	var protected protectedMetadata
	if _, _, err := m.getJSON(ctx, resourceURL, &protected); err != nil {
		return protectedMetadata{}, authorizationMetadata{}, err
	}
	issuer := ""
	for _, candidate := range protected.AuthorizationServers {
		if validHTTPURL(candidate, false) {
			issuer = strings.TrimRight(candidate, "/")
			break
		}
	}
	if issuer == "" {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth resource metadata has no HTTPS authorization server")
	}
	var authorization authorizationMetadata
	if _, _, err := m.getJSON(ctx, authorizationMetadataURL(issuer), &authorization); err != nil {
		return protectedMetadata{}, authorizationMetadata{}, err
	}
	if authorization.Issuer != "" && strings.TrimRight(authorization.Issuer, "/") != issuer {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth issuer metadata does not match authorization server")
	}
	if authorization.Issuer == "" {
		authorization.Issuer = issuer
	}
	if !validHTTPURL(authorization.AuthorizationEndpoint, false) || !validHTTPURL(authorization.TokenEndpoint, false) {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth issuer metadata has invalid endpoints")
	}
	if len(authorization.CodeChallengeMethodsSupported) > 0 && !contains(authorization.CodeChallengeMethodsSupported, "S256") {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth issuer does not support PKCE S256")
	}
	if len(authorization.GrantTypesSupported) > 0 && (!contains(authorization.GrantTypesSupported, "authorization_code") || !contains(authorization.GrantTypesSupported, "refresh_token")) {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth issuer does not support authorization_code and refresh_token")
	}
	if len(authorization.ResponseTypesSupported) > 0 && !contains(authorization.ResponseTypesSupported, "code") {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth issuer does not support authorization code responses")
	}
	if len(authorization.TokenEndpointAuthMethodsSupported) > 0 && !contains(authorization.TokenEndpointAuthMethodsSupported, "none") {
		return protectedMetadata{}, authorizationMetadata{}, errors.New("OAuth issuer does not support public clients")
	}
	return protected, authorization, nil
}

func (m *Manager) register(ctx context.Context, endpoint, ref, redirect string, metadata authorizationMetadata, resource string, cfg Config) (clientRecord, error) {
	if !validHTTPURL(endpoint, true) {
		return clientRecord{}, errors.New("OAuth issuer does not advertise dynamic client registration")
	}
	payload := map[string]any{
		"client_name":                firstNonEmpty(cfg.ClientName, "gptadmin-child-"+ref),
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	body, _ := json.Marshal(payload)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return clientRecord{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := m.httpClient.Do(request)
	if err != nil {
		return clientRecord{}, fmt.Errorf("OAuth dynamic registration failed: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPBody+1))
	if err != nil || len(data) > maxHTTPBody {
		return clientRecord{}, errors.New("OAuth dynamic registration response is unreadable")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return clientRecord{}, fmt.Errorf("OAuth dynamic registration returned HTTP %d", response.StatusCode)
	}
	var registered struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(data, &registered); err != nil || !validString(registered.ClientID) {
		return clientRecord{}, errors.New("OAuth dynamic registration returned no client_id")
	}
	issuer := metadata.Issuer
	if issuer == "" {
		issuer = strings.TrimRight(endpoint, "/")
	}
	return clientRecord{ClientID: registered.ClientID, Issuer: issuer, AuthorizationURL: metadata.AuthorizationEndpoint, TokenURL: metadata.TokenEndpoint, RedirectURI: redirect, Resource: resource, RegisteredAt: time.Now().Unix()}, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (m *Manager) Start(ctx context.Context, ref, childURL string, cfg Config) (StartResult, error) {
	if !cfg.Enabled {
		return StartResult{}, errors.New("OAuth is not enabled for this child")
	}
	if !validString(ref) || len(ref) > 256 {
		return StartResult{}, errors.New("invalid child ref")
	}
	resource := firstNonEmpty(cfg.Resource, childURL)
	redirect, err := m.redirectURI(cfg)
	if err != nil {
		return StartResult{}, err
	}
	protected, metadata, err := m.discover(ctx, resource)
	if err != nil {
		return StartResult{}, err
	}
	resource = firstNonEmpty(protected.Resource, resource)
	scope := strings.TrimSpace(cfg.Scope)
	if scope == "" {
		scope = strings.Join(protected.ScopesSupported, " ")
	}
	if len([]byte(scope)) > maxStringBytes {
		return StartResult{}, errors.New("OAuth scope is too long")
	}
	issuer := strings.TrimRight(metadata.Issuer, "/")
	m.mu.Lock()
	if err := m.loadLocked(); err != nil {
		m.mu.Unlock()
		return StartResult{}, err
	}
	client := m.state.Clients[ref]
	if client.ClientID == "" || client.Issuer != issuer || client.RedirectURI != redirect || client.Resource != resource {
		m.mu.Unlock()
		client, err = m.register(ctx, metadata.RegistrationEndpoint, ref, redirect, metadata, resource, cfg)
		if err != nil {
			return StartResult{}, err
		}
		m.mu.Lock()
		if err := m.loadLocked(); err != nil {
			m.mu.Unlock()
			return StartResult{}, err
		}
		m.state.Clients[ref] = client
		m.mu.Unlock()
	} else {
		m.mu.Unlock()
	}
	state, err := randomString(32)
	if err != nil {
		return StartResult{}, err
	}
	verifier, err := randomString(48)
	if err != nil {
		return StartResult{}, err
	}
	now := time.Now().Unix()
	pending := pendingState{Ref: ref, CodeVerifier: verifier, ClientID: client.ClientID, Issuer: issuer, AuthorizationURL: client.AuthorizationURL, TokenURL: client.TokenURL, RedirectURI: redirect, Resource: resource, Scope: scope, CreatedAt: now, ExpiresAt: time.Now().Add(stateTTL).Unix()}
	auth, err := url.Parse(client.AuthorizationURL)
	if err != nil || !validHTTPURL(client.AuthorizationURL, true) {
		return StartResult{}, errors.New("OAuth authorization endpoint is invalid")
	}
	query := auth.Query()
	query.Set("response_type", "code")
	query.Set("client_id", client.ClientID)
	query.Set("redirect_uri", redirect)
	query.Set("code_challenge", pkceChallenge(verifier))
	query.Set("code_challenge_method", "S256")
	query.Set("state", state)
	query.Set("resource", resource)
	if scope != "" {
		query.Set("scope", scope)
	}
	auth.RawQuery = query.Encode()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return StartResult{}, err
	}
	for key, old := range m.state.Pending {
		if old.ExpiresAt <= now {
			delete(m.state.Pending, key)
		}
	}
	if len(m.state.Pending) >= maxStateItems {
		return StartResult{}, errors.New("too many pending OAuth authorizations")
	}
	m.state.Pending[state] = pending
	if err := m.saveLocked(); err != nil {
		delete(m.state.Pending, state)
		return StartResult{}, err
	}
	return StartResult{AuthorizationURL: auth.String(), State: state, ExpiresAt: pending.ExpiresAt, Resource: resource}, nil
}

type tokenResponse struct {
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	TokenType             string `json:"token_type"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	Scope                 string `json:"scope"`
	Error                 string `json:"error"`
}

func (m *Manager) tokenRequest(ctx context.Context, endpoint string, values url.Values) (tokenResponse, error) {
	if !validHTTPURL(endpoint, true) {
		return tokenResponse{}, errors.New("OAuth token endpoint is invalid")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := m.httpClient.Do(request)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("OAuth token request failed: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPBody+1))
	if err != nil || len(body) > maxHTTPBody {
		return tokenResponse{}, errors.New("OAuth token response is unreadable")
	}
	var token tokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return tokenResponse{}, errors.New("OAuth token response is invalid")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || token.Error != "" || !validString(token.AccessToken) {
		return tokenResponse{}, errors.New("OAuth token exchange was rejected")
	}
	return token, nil
}

func (m *Manager) Complete(ctx context.Context, state, code string) error {
	_, err := m.CompleteRef(ctx, state, code)
	return err
}

// CompleteRef finishes one pending authorization and names the child it was for.
func (m *Manager) CompleteRef(ctx context.Context, state, code string) (string, error) {
	if !validString(state) || len(state) > 256 || !validString(code) || len(code) > maxStringBytes {
		return "", errors.New("invalid OAuth callback")
	}
	now := time.Now().Unix()
	m.mu.Lock()
	if err := m.loadLocked(); err != nil {
		m.mu.Unlock()
		return "", err
	}
	pending, ok := m.state.Pending[state]
	if !ok || pending.ExpiresAt < now {
		if ok {
			delete(m.state.Pending, state)
			_ = m.saveLocked()
		}
		m.mu.Unlock()
		return "", errors.New("OAuth callback state is invalid or expired")
	}
	delete(m.state.Pending, state)
	if err := m.saveLocked(); err != nil {
		m.mu.Unlock()
		return "", errors.New("OAuth callback state could not be consumed")
	}
	m.mu.Unlock()
	values := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {pending.RedirectURI}, "client_id": {pending.ClientID}, "code_verifier": {pending.CodeVerifier}, "resource": {pending.Resource}}
	token, err := m.tokenRequest(ctx, pending.TokenURL, values)
	if err != nil {
		return "", err
	}
	obtained := time.Now().Unix()
	record := tokenRecord{AccessToken: token.AccessToken, RefreshToken: token.RefreshToken, TokenType: firstNonEmpty(token.TokenType, "Bearer"), ClientID: pending.ClientID, Issuer: pending.Issuer, TokenURL: pending.TokenURL, Resource: pending.Resource, Scope: firstNonEmpty(token.Scope, pending.Scope), ObtainedAt: obtained}
	if token.ExpiresIn > 0 {
		record.ExpiresAt = obtained + token.ExpiresIn
	}
	if token.RefreshTokenExpiresIn > 0 {
		record.RefreshExpiresAt = obtained + token.RefreshTokenExpiresIn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return "", err
	}
	m.state.Tokens[pending.Ref] = record
	return pending.Ref, m.saveLocked()
}

// Cancel consumes a pending state after an authorization server returned an
// OAuth error. The state remains one-use even when the user denied consent.
func (m *Manager) Cancel(state string) {
	if strings.TrimSpace(state) == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadLocked() != nil {
		return
	}
	if _, ok := m.state.Pending[state]; ok {
		delete(m.state.Pending, state)
		_ = m.saveLocked()
	}
}

func (m *Manager) refresh(ctx context.Context, ref string, record tokenRecord) (string, error) {
	if record.RefreshToken == "" || (record.RefreshExpiresAt > 0 && record.RefreshExpiresAt <= time.Now().Unix()) {
		return "", &AuthRequiredError{Ref: ref}
	}
	values := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {record.RefreshToken}, "client_id": {record.ClientID}, "resource": {record.Resource}}
	token, err := m.tokenRequest(ctx, record.TokenURL, values)
	if err != nil {
		return "", &AuthRequiredError{Ref: ref}
	}
	now := time.Now().Unix()
	if token.RefreshToken == "" {
		token.RefreshToken = record.RefreshToken
	}
	updated := record
	updated.AccessToken = token.AccessToken
	updated.RefreshToken = token.RefreshToken
	updated.TokenType = firstNonEmpty(token.TokenType, record.TokenType, "Bearer")
	updated.Scope = firstNonEmpty(token.Scope, record.Scope)
	updated.ObtainedAt = now
	updated.ExpiresAt = 0
	updated.RefreshExpiresAt = record.RefreshExpiresAt
	if token.ExpiresIn > 0 {
		updated.ExpiresAt = now + token.ExpiresIn
	}
	if token.RefreshTokenExpiresIn > 0 {
		updated.RefreshExpiresAt = now + token.RefreshTokenExpiresIn
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return "", err
	}
	m.state.Tokens[ref] = updated
	if err := m.saveLocked(); err != nil {
		return "", err
	}
	return updated.AccessToken, nil
}

func (m *Manager) AccessToken(ctx context.Context, ref, childURL string, cfg Config) (string, error) {
	if !cfg.Enabled {
		return "", nil
	}
	m.mu.Lock()
	if err := m.loadLocked(); err != nil {
		m.mu.Unlock()
		return "", err
	}
	record, ok := m.state.Tokens[ref]
	m.mu.Unlock()
	if !ok || record.AccessToken == "" {
		return "", &AuthRequiredError{Ref: ref}
	}
	if record.ExpiresAt == 0 || record.ExpiresAt > time.Now().Add(refreshSkew).Unix() {
		return record.AccessToken, nil
	}
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	m.mu.Lock()
	if err := m.loadLocked(); err != nil {
		m.mu.Unlock()
		return "", err
	}
	record, ok = m.state.Tokens[ref]
	m.mu.Unlock()
	if !ok || record.AccessToken == "" {
		return "", &AuthRequiredError{Ref: ref}
	}
	if record.ExpiresAt == 0 || record.ExpiresAt > time.Now().Add(refreshSkew).Unix() {
		return record.AccessToken, nil
	}
	_ = childURL
	return m.refresh(ctx, ref, record)
}

func (m *Manager) Status(ref string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return Status{}, err
	}
	now := time.Now().Unix()
	for _, pending := range m.state.Pending {
		if pending.Ref == ref && pending.ExpiresAt > now {
			return Status{State: "pending", PendingExpiresAt: pending.ExpiresAt}, nil
		}
	}
	record, ok := m.state.Tokens[ref]
	if !ok || record.AccessToken == "" {
		return Status{State: "auth_required"}, nil
	}
	status := Status{State: "authorized", Scope: record.Scope, ExpiresAt: record.ExpiresAt, RefreshExpiresAt: record.RefreshExpiresAt}
	if record.ExpiresAt > 0 && record.ExpiresAt <= now && (record.RefreshToken == "" || (record.RefreshExpiresAt > 0 && record.RefreshExpiresAt <= now)) {
		status.State = "auth_required"
	}
	return status, nil
}
