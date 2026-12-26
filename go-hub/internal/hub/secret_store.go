package hub

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	secretKeySize = 32
	minSecretTTL  = time.Minute
	maxSecretTTL  = time.Hour
)

var validSecretEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// SecretStoreError is a stable, non-sensitive error category for secret-store callers.
type SecretStoreError string

func (e SecretStoreError) Error() string { return string(e) }

const (
	ErrSecretNotFound           SecretStoreError = "secret not found"
	ErrSecretRequestConsumed    SecretStoreError = "secret request already consumed"
	ErrSecretRequestExpired     SecretStoreError = "secret request expired"
	ErrSecretRequestNotReady    SecretStoreError = "secret request is not ready"
	ErrSecretInvalidLabel       SecretStoreError = "secret label is invalid"
	ErrSecretInvalidEnvironment SecretStoreError = "secret environment name is invalid"
	ErrSecretInvalidTTL         SecretStoreError = "secret request TTL is invalid"
	ErrSecretInvalidOwner       SecretStoreError = "secret owner is invalid"
	ErrSecretInvalidToken       SecretStoreError = "secret token is invalid"
	ErrSecretStoreCorrupt       SecretStoreError = "secret store is corrupt"
	ErrSecretSynced             SecretStoreError = "this secret comes from Bitwarden; delete it there and it disappears here within minutes"
)

// ErrSecretInvalidEnvName is kept as a descriptive alias for HTTP/MCP callers.
var ErrSecretInvalidEnvName = ErrSecretInvalidEnvironment

// SecretIngressRequest is the opaque metadata returned when a browser request is created.
type SecretIngressRequest struct {
	Ref       string    `json:"ref"`
	Label     string    `json:"label"`
	EnvName   string    `json:"env_name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// SecretReference identifies a secret without containing its value.
type SecretReference struct {
	Ref       string    `json:"ref"`
	Label     string    `json:"label"`
	EnvName   string    `json:"env_name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type persistedSecretRequest struct {
	SingleUse bool `json:"single_use,omitempty"`
	// Named secrets outlive their input link: once submitted they stay ready
	// until replaced or forgotten. Scope holds hosts, URLs or app names.
	Name             string   `json:"name,omitempty"`
	Scope            []string `json:"scope,omitempty"`
	Account          string   `json:"account,omitempty"`
	Remember         bool     `json:"remember,omitempty"`
	Ref              string   `json:"ref"`
	TokenHash        string   `json:"token_hash"`
	OwnerFingerprint string   `json:"owner_fingerprint"`
	Label            string   `json:"label"`
	EnvName          string   `json:"env_name"`
	Status           string   `json:"status"`
	CreatedAt        int64    `json:"created_at"`
	ExpiresAt        int64    `json:"expires_at"`
	// Digests of the generate call that made this secret, for its retries.
	GenerateKey     string `json:"generate_key,omitempty"`
	GenerateRequest string `json:"generate_request,omitempty"`
	// GeneratedBy is the caller of that generate call, once promote made the
	// secret a shared one.
	GeneratedBy string `json:"generated_by,omitempty"`
	// Bitwarden link. External is "bitwarden:<item id>". ExternalHash is the
	// HMAC of the value both sides held at the last sync. ExternalOld marks
	// NAME.old of a synced secret. SyncProblem tells the human why a sync waits.
	External     string `json:"external,omitempty"`
	ExternalHash string `json:"external_hash,omitempty"`
	ExternalOld  bool   `json:"external_old,omitempty"`
	SyncProblem  string `json:"sync_problem,omitempty"`
}

type persistedSecretState struct {
	Sets     map[string]string                 `json:"sets,omitempty"`
	Requests map[string]persistedSecretRequest `json:"requests"`
}

type quorumSecretIngressState struct {
	Sets     map[string]string                 `json:"sets,omitempty"`
	Requests map[string]persistedSecretRequest `json:"requests"`
	Values   map[string]string                 `json:"values"`
}

type persistedSecretRecord struct {
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// SecretStore owns encrypted one-time browser secret requests and their references.
type SecretStore struct {
	configDir string
	storeDir  string
	keyFile   string
	stateFile string
	now       func() time.Time

	mu              sync.Mutex
	key             []byte
	cipher          cipher.AEAD
	requests        map[string]persistedSecretRequest
	sets            map[string]string
	commitAuthority func(any) error
}

// NewSecretStore loads or creates the AES-256-GCM key and persistent request state.
func NewSecretStore(configDir, storeDir, keyFile string, now func() time.Time) (*SecretStore, error) {
	return newSecretStore(configDir, storeDir, keyFile, filepath.Join(storeDir, "requests.json"), now)
}

// NewSecretStoreWithStateFile is the configurable constructor used by Hub deployments.
func NewSecretStoreWithStateFile(configDir, storeDir, keyFile, stateFile string, now func() time.Time) (*SecretStore, error) {
	return newSecretStore(configDir, storeDir, keyFile, stateFile, now)
}

func newSecretStore(configDir, storeDir, keyFile, stateFile string, now func() time.Time) (*SecretStore, error) {
	if strings.TrimSpace(configDir) == "" || strings.TrimSpace(storeDir) == "" || strings.TrimSpace(keyFile) == "" {
		return nil, fmt.Errorf("create secret store: %w", ErrSecretStoreCorrupt)
	}
	if strings.TrimSpace(stateFile) == "" {
		return nil, fmt.Errorf("create secret store: %w", ErrSecretStoreCorrupt)
	}
	if now == nil {
		now = time.Now
	}
	if err := ensureSecretParent(configDir, configDir); err != nil {
		return nil, fmt.Errorf("create secret config directory: %w", err)
	}
	if err := ensurePrivateDir(storeDir); err != nil {
		return nil, fmt.Errorf("create secret store directory: %w", err)
	}
	if err := ensureSecretParent(filepath.Dir(keyFile), configDir); err != nil {
		return nil, fmt.Errorf("create secret key directory: %w", err)
	}
	key, err := loadOrCreateSecretKey(keyFile, configDir)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		zeroBytes(key)
		return nil, fmt.Errorf("create secret cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		zeroBytes(key)
		return nil, fmt.Errorf("create secret AEAD: %w", err)
	}
	state, err := loadSecretState(stateFile)
	if err != nil {
		zeroBytes(key)
		return nil, err
	}
	if err := validateSecretRecords(storeDir, state.Requests); err != nil {
		zeroBytes(key)
		return nil, err
	}
	return &SecretStore{
		configDir: configDir,
		storeDir:  storeDir,
		keyFile:   keyFile,
		stateFile: stateFile,
		now:       now,
		key:       key,
		cipher:    aead,
		requests:  state.Requests,
		sets:      state.Sets,
	}, nil
}

// CreateRequest creates a caller-owned, single-use browser request.
func (s *SecretStore) CreateRequest(ownerFingerprint, label, envName string, ttl time.Duration) (SecretIngressRequest, string, error) {
	return s.createRequest(ownerFingerprint, label, envName, ttl, false)
}

func (s *SecretStore) createRequest(ownerFingerprint, label, envName string, ttl time.Duration, singleUse bool) (SecretIngressRequest, string, error) {
	return s.createNamedRequest(ownerFingerprint, label, envName, ttl, singleUse, SecretRequestMeta{})
}

func (s *SecretStore) createNamedRequest(ownerFingerprint, label, envName string, ttl time.Duration, singleUse bool, meta SecretRequestMeta) (SecretIngressRequest, string, error) {
	if strings.TrimSpace(ownerFingerprint) == "" {
		return SecretIngressRequest{}, "", ErrSecretInvalidOwner
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return SecretIngressRequest{}, "", ErrSecretInvalidLabel
	}
	if !validSecretEnvName.MatchString(envName) {
		return SecretIngressRequest{}, "", ErrSecretInvalidEnvironment
	}
	if ttl < minSecretTTL || ttl > maxSecretTTL {
		return SecretIngressRequest{}, "", ErrSecretInvalidTTL
	}

	ref, err := randomSecretString(18)
	if err != nil {
		return SecretIngressRequest{}, "", fmt.Errorf("create secret reference: %w", err)
	}
	rawToken, err := randomSecretString(32)
	if err != nil {
		return SecretIngressRequest{}, "", fmt.Errorf("create secret token: %w", err)
	}
	now := s.now()
	persisted := persistedSecretRequest{
		SingleUse:        singleUse && !meta.Remember,
		Name:             strings.TrimSpace(meta.Name),
		Scope:            normalizeSecretScopes(meta.Scope),
		Account:          strings.TrimSpace(meta.Account),
		Remember:         meta.Remember,
		External:         meta.External,
		ExternalHash:     meta.ExternalHash,
		Ref:              ref,
		TokenHash:        hashSecretToken(rawToken),
		OwnerFingerprint: ownerFingerprint,
		Label:            label,
		EnvName:          envName,
		Status:           "pending",
		CreatedAt:        now.UnixNano(),
		ExpiresAt:        now.Add(ttl).UnixNano(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests[ref] = persisted
	if err := s.saveStateLocked(); err != nil {
		delete(s.requests, ref)
		return SecretIngressRequest{}, "", err
	}
	return secretIngressRequestFromPersisted(persisted), rawToken, nil
}

// ConsumeRequest validates and atomically consumes rawToken, storing only encrypted content.
func (s *SecretStore) ConsumeRequest(rawToken, value string) (SecretReference, error) {
	return s.consumeRequest(rawToken, value, nil)
}

// Browser changes use compare-and-swap; ordinary ingress retains its replacement semantics.
func (s *SecretStore) consumeRequest(rawToken, value string, expected *string) (SecretReference, error) {
	if rawToken == "" {
		return SecretReference{}, ErrSecretInvalidToken
	}
	tokenHash := hashSecretToken(rawToken)
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, request, ok := s.findRequestByTokenHashLocked(tokenHash)
	if !ok {
		return SecretReference{}, ErrSecretNotFound
	}
	if request.Status == "ready" || request.Status == "consumed" {
		return SecretReference{}, ErrSecretRequestConsumed
	}
	if request.Status != "pending" {
		return SecretReference{}, ErrSecretNotFound
	}
	if s.now().UnixNano() >= request.ExpiresAt {
		return SecretReference{}, ErrSecretRequestExpired
	}

	if expected != nil {
		matched := *expected == ""
		for oldRef, old := range s.requests {
			if replaces(request, old) {
				if oldRef != *expected {
					return SecretReference{}, ErrSecretRequestConsumed
				}
				matched = true
			}
		}
		if !matched {
			return SecretReference{}, ErrSecretRequestConsumed
		}
	}
	if request.Remember && request.External == "" && replacesSynced(s.requests, request) {
		return SecretReference{}, ErrSecretSynced
	}
	if err := s.writeEncryptedRecord(ref, []byte(value)); err != nil {
		return SecretReference{}, err
	}
	previous, original := s.requests, request
	if request.Remember {
		s.requests = retireReplacedSecrets(s.requests, request)
		request.ExpiresAt = rememberedSecretExpiry
	}
	request.Status = "ready"
	s.requests[ref] = request
	if err := s.saveStateLocked(); err != nil {
		s.requests = previous
		deleteErr := os.Remove(s.recordPath(ref))
		if deleteErr != nil && !errors.Is(deleteErr, os.ErrNotExist) {
			return SecretReference{}, fmt.Errorf("persist consumed secret request: %w (cleanup: %v)", err, deleteErr)
		}
		s.requests[ref] = original
		return SecretReference{}, err
	}
	s.removeRetiredRecordsLocked(previous)
	return secretReferenceFromPersisted(request), nil
}

// Status returns reference metadata and readiness without returning the secret value.
func (s *SecretStore) Status(ref, ownerFingerprint string) (SecretReference, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	request, ok := s.requests[ref]
	if !ok || request.OwnerFingerprint != ownerFingerprint {
		return SecretReference{}, ErrSecretNotFound
	}
	if s.now().UnixNano() >= request.ExpiresAt {
		return SecretReference{}, ErrSecretRequestExpired
	}
	if request.Status == "ready" {
		if _, err := os.Stat(s.recordPath(ref)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return SecretReference{}, ErrSecretNotFound
			}
			return SecretReference{}, fmt.Errorf("check encrypted secret record: %w", err)
		}
	}
	return secretReferenceFromPersisted(request), nil
}

// Resolve decrypts a ready secret for immediate use by an authorized internal job.
func (s *SecretStore) Resolve(ref, ownerFingerprint string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	request, ok := s.requests[ref]
	if !ok || request.OwnerFingerprint != ownerFingerprint {
		return "", ErrSecretNotFound
	}
	if s.now().UnixNano() >= request.ExpiresAt {
		return "", ErrSecretRequestExpired
	}
	if request.Status == "pending" {
		return "", ErrSecretRequestNotReady
	}
	if request.Status != "ready" {
		return "", ErrSecretNotFound
	}
	value, err := s.decryptRecord(ref)
	if err != nil || !request.SingleUse {
		return value, err
	}
	// Commit retirement before releasing plaintext. Concurrent resolves on this
	// writer share the same lock, and a successor restores the committed map.
	delete(s.requests, ref)
	if err := s.saveStateLocked(); err != nil {
		s.requests[ref] = request
		return "", err
	}
	if err := os.Remove(s.recordPath(ref)); err != nil {
		return "", fmt.Errorf("remove retired secret record: %w", err)
	}
	return value, nil
}

func (s *SecretStore) findRequestByTokenHashLocked(tokenHash string) (string, persistedSecretRequest, bool) {
	for ref, request := range s.requests {
		if subtle.ConstantTimeCompare([]byte(request.TokenHash), []byte(tokenHash)) == 1 {
			return ref, request, true
		}
	}
	return "", persistedSecretRequest{}, false
}

func (s *SecretStore) saveStateLocked() error {
	if s.commitAuthority != nil {
		state, err := s.quorumStateLocked()
		if err != nil {
			return err
		}
		if err := s.commitAuthority(state); err != nil {
			return fmt.Errorf("commit quorum secret ingress state: %w", err)
		}
	}
	data, err := json.MarshalIndent(persistedSecretState{Requests: s.requests, Sets: s.sets}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal secret state: %w", err)
	}
	return writeSecretFileAtomic(s.stateFile, append(data, '\n'), s.configDir)
}

func (s *SecretStore) quorumStateLocked() (quorumSecretIngressState, error) {
	state := quorumSecretIngressState{
		Sets:     s.sets,
		Requests: make(map[string]persistedSecretRequest, len(s.requests)),
		Values:   map[string]string{},
	}
	for ref, request := range s.requests {
		state.Requests[ref] = request
		if request.Status != "ready" {
			continue
		}
		value, err := s.decryptRecord(ref)
		if err != nil {
			return quorumSecretIngressState{}, err
		}
		state.Values[ref] = value
	}
	return state, nil
}

func (s *SecretStore) quorumAuthorityState() (quorumSecretIngressState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quorumStateLocked()
}

func (s *SecretStore) restoreQuorumAuthorityState(state quorumSecretIngressState) error {
	if state.Requests == nil || state.Values == nil {
		return fmt.Errorf("restore quorum secret ingress: %w", ErrSecretStoreCorrupt)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for ref, request := range state.Requests {
		if ref == "" || request.Ref != ref || request.TokenHash == "" || request.OwnerFingerprint == "" || request.Label == "" || !validSecretEnvName.MatchString(request.EnvName) {
			return fmt.Errorf("validate quorum secret ingress: %w", ErrSecretStoreCorrupt)
		}
		switch request.Status {
		case "pending":
			if _, exists := state.Values[ref]; exists {
				return fmt.Errorf("pending quorum secret request carries a value: %w", ErrSecretStoreCorrupt)
			}
		case "ready":
			if _, exists := state.Values[ref]; !exists {
				return fmt.Errorf("ready quorum secret request is missing its value: %w", ErrSecretStoreCorrupt)
			}
		default:
			return fmt.Errorf("validate quorum secret status %q: %w", request.Status, ErrSecretStoreCorrupt)
		}
	}
	for ref := range state.Values {
		if _, exists := state.Requests[ref]; !exists {
			return fmt.Errorf("orphan quorum secret value: %w", ErrSecretStoreCorrupt)
		}
	}
	for ref, value := range state.Values {
		if err := s.writeEncryptedRecord(ref, []byte(value)); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(persistedSecretState{Requests: state.Requests, Sets: state.Sets}, "", "  ")
	if err != nil {
		return err
	}
	if err := writeSecretFileAtomic(s.stateFile, append(data, '\n'), s.configDir); err != nil {
		return err
	}
	for ref := range s.requests {
		if _, exists := state.Requests[ref]; !exists {
			if err := os.Remove(s.recordPath(ref)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	s.requests = make(map[string]persistedSecretRequest, len(state.Requests))
	s.sets = state.Sets
	for ref, request := range state.Requests {
		s.requests[ref] = request
	}
	return nil
}

func (s *SecretStore) writeEncryptedRecord(ref string, value []byte) error {
	nonce := make([]byte, s.cipher.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		zeroBytes(nonce)
		return fmt.Errorf("create secret nonce: %w", err)
	}
	ciphertext := s.cipher.Seal(nil, nonce, value, nil)
	zeroBytes(value)
	record := persistedSecretRecord{
		Nonce:      base64.RawURLEncoding.EncodeToString(nonce),
		Ciphertext: base64.RawURLEncoding.EncodeToString(ciphertext),
	}
	zeroBytes(nonce)
	zeroBytes(ciphertext)
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal encrypted secret record: %w", err)
	}
	return writeSecretFileAtomic(s.recordPath(ref), append(data, '\n'))
}

func (s *SecretStore) decryptRecord(ref string) (string, error) {
	data, err := os.ReadFile(s.recordPath(ref))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrSecretNotFound
		}
		return "", fmt.Errorf("read encrypted secret record: %w", err)
	}
	var record persistedSecretRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return "", fmt.Errorf("parse encrypted secret record: %w", ErrSecretStoreCorrupt)
	}
	nonce, err := base64.RawURLEncoding.DecodeString(record.Nonce)
	if err != nil {
		return "", fmt.Errorf("decode encrypted secret nonce: %w", ErrSecretStoreCorrupt)
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(record.Ciphertext)
	if err != nil {
		zeroBytes(nonce)
		return "", fmt.Errorf("decode encrypted secret content: %w", ErrSecretStoreCorrupt)
	}
	plaintext, err := s.cipher.Open(nil, nonce, ciphertext, nil)
	zeroBytes(nonce)
	zeroBytes(ciphertext)
	if err != nil {
		zeroBytes(plaintext)
		return "", fmt.Errorf("decrypt encrypted secret record: %w", ErrSecretStoreCorrupt)
	}
	value := string(plaintext)
	zeroBytes(plaintext)
	return value, nil
}

func (s *SecretStore) recordPath(ref string) string {
	return filepath.Join(s.storeDir, ref+".json")
}

func secretIngressRequestFromPersisted(request persistedSecretRequest) SecretIngressRequest {
	return SecretIngressRequest{
		Ref:       request.Ref,
		Label:     request.Label,
		EnvName:   request.EnvName,
		Status:    request.Status,
		CreatedAt: time.Unix(0, request.CreatedAt).UTC(),
		ExpiresAt: time.Unix(0, request.ExpiresAt).UTC(),
	}
}

func secretReferenceFromPersisted(request persistedSecretRequest) SecretReference {
	return SecretReference{
		Ref:       request.Ref,
		Label:     request.Label,
		EnvName:   request.EnvName,
		Status:    request.Status,
		CreatedAt: time.Unix(0, request.CreatedAt).UTC(),
		ExpiresAt: time.Unix(0, request.ExpiresAt).UTC(),
	}
}

func loadSecretState(path string) (*persistedSecretState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &persistedSecretState{Requests: make(map[string]persistedSecretRequest)}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read secret state: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("validate secret state: %w", ErrSecretStoreCorrupt)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("restrict secret state permissions: %w", err)
	}
	var state persistedSecretState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse secret state: %w", ErrSecretStoreCorrupt)
	}
	if state.Requests == nil {
		state.Requests = make(map[string]persistedSecretRequest)
	}
	for ref, request := range state.Requests {
		if ref == "" || request.Ref != ref || request.TokenHash == "" || request.OwnerFingerprint == "" || request.Label == "" || !validSecretEnvName.MatchString(request.EnvName) {
			return nil, fmt.Errorf("validate secret state: %w", ErrSecretStoreCorrupt)
		}
	}
	return &state, nil
}

func validateSecretRecords(storeDir string, requests map[string]persistedSecretRequest) error {
	for ref, request := range requests {
		if request.Status != "pending" && request.Status != "ready" {
			return fmt.Errorf("validate secret state status %q: %w", request.Status, ErrSecretStoreCorrupt)
		}
		if request.Status != "ready" {
			continue
		}
		recordPath := filepath.Join(storeDir, ref+".json")
		info, err := os.Lstat(recordPath)
		if err != nil {
			return fmt.Errorf("validate encrypted secret record %q: %w", ref, ErrSecretStoreCorrupt)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("validate encrypted secret record %q: %w", ref, ErrSecretStoreCorrupt)
		}
		if err := os.Chmod(recordPath, 0o600); err != nil {
			return fmt.Errorf("restrict encrypted secret record %q: %w", ref, err)
		}
	}
	return nil
}

func loadOrCreateSecretKey(path string, sharedConfig ...string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if err == nil {
		if len(key) != secretKeySize {
			zeroBytes(key)
			return nil, fmt.Errorf("load secret key: %w", ErrSecretStoreCorrupt)
		}
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			zeroBytes(key)
			return nil, fmt.Errorf("load secret key: %w", ErrSecretStoreCorrupt)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			zeroBytes(key)
			return nil, fmt.Errorf("restrict secret key permissions: %w", err)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read secret key: %w", err)
	}
	key = make([]byte, secretKeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		zeroBytes(key)
		return nil, fmt.Errorf("create secret key: %w", err)
	}
	if err := writeSecretFileAtomic(path, key, sharedConfig...); err != nil {
		zeroBytes(key)
		return nil, fmt.Errorf("persist secret key: %w", err)
	}
	return key, nil
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

// ensureSecretParent preserves only an existing shared config directory's
// traverse mask. chmod(0700) would revoke named-user ACL traversal. Private
// secret subdirectories remain 0700 and every secret file remains 0600.
func ensureSecretParent(path string, sharedConfig ...string) error {
	if len(sharedConfig) == 0 || filepath.Clean(path) != filepath.Clean(sharedConfig[0]) {
		return ensurePrivateDir(path)
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return os.MkdirAll(path, 0700)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("secret config parent is not a directory")
	}
	return os.Chmod(path, 0700|(info.Mode().Perm()&0010))
}

func writeSecretFileAtomic(path string, data []byte, sharedConfig ...string) error {
	dir := filepath.Dir(path)
	if err := ensureSecretParent(dir, sharedConfig...); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".secret-store-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return nil
}

func randomSecretString(size int) (string, error) {
	b := make([]byte, size)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		zeroBytes(b)
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(b)
	zeroBytes(b)
	return encoded, nil
}

func hashSecretToken(rawToken string) string {
	digest := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(digest[:])
}

func zeroBytes(value []byte) {
	for i := range value {
		value[i] = 0
	}
}
