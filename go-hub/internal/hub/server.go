package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/megamen32/gptadmin/bezhook/publisher"
	"github.com/megamen32/gptadmin/go-hub/internal/cloudos"
	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
	"github.com/megamen32/gptadmin/go-hub/internal/meshlink"
	"github.com/megamen32/gptadmin/go-hub/internal/meshroute"
	"github.com/megamen32/gptadmin/go-shellmcp/effectschema"
	"github.com/megamen32/gptadmin/go-shellmcp/hubroute"
	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
	"github.com/megamen32/gptadmin/go-shellmcp/partialwire"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
	"github.com/megamen32/gptadmin/go-shellmcp/transferlimits"
)

var BuildVersion = "go-dev"
var GitCommit = "worktree"

const defaultJWTKeyID = "gptadmin-hs256-v1"

const mcpProtocolVersion = "2026-07-28"

const defaultManagedMCPTokenTTLDays = 5 * 365

const configuredMCPBearerTokenKind = "configured_opaque_migration"

// legacyCtlTokenDeadline is the fixed end of the one-week migration window.
// After this instant only AdminPassword sessions and scoped OAuth JWTs may
// authenticate human/MCP requests.
var legacyCtlTokenDeadline = time.Date(2026, 7, 27, 0, 0, 0, 0, time.UTC)

type Config struct {
	OriginalRoutesFile            string
	OperationSequenceExecutorPins map[string]string

	OperationSequenceV1    bool
	BezHookEnabled         string
	ApprovalInbox          bool
	Addr                   string
	ConfigDir              string
	MeshMode               string
	OrderedConfigFile      string
	QuorumConfigFile       string
	LegacyQuorumConfigFile string
	PublicDir              string
	ArtifactDir            string
	CtlToken               string
	RelayAgentToken        string
	ShellToken             string
	// StandaloneAutoTrust marks a single-computer install (installer-set
	// GPTADMIN_STANDALONE=1): the agent installed alongside this Hub shares
	// the Hub's own shell credential, so it is trusted without a pending
	// approval round-trip. Fleet Hubs never set this and keep the gate.
	StandaloneAutoTrust bool
	// NodePeersJSON maps explicit shell targets to independently reachable node origins.
	NodePeersJSON string
	// FleetTransferAllowlistJSON contains exact file:<node> source/destination pairs.
	FleetTransferAllowlistJSON string
	FleetTransferDenylistJSON  string
	HTTPServiceHost            string
	MeshCoreSocket             string
	MeshCoreHostID             string
	// NodeIdentityFile pins this node's mesh identity; membership heartbeat
	// and view replication activate only when it exists and parses.
	NodeIdentityFile string
	// NodeSeedURL is the bootstrap origin used before the identity records
	// the writer URL returned by join/heartbeat.
	NodeSeedURL string
	// NodeWriterConnectTo pins the writer's physical address while keeping
	// the writer URL hostname for verified TLS/SNI.
	NodeWriterConnectTo string
	// NodeHeartbeatInterval controls member announcements only. Zero or values
	// outside 1..30 seconds keep the production default of 30 seconds.
	NodeHeartbeatInterval time.Duration
	// Partial answers of one running call that the Hub keeps in memory.
	PartialBytes int
	// NodePublicURL is the routable origin this node advertises in membership.
	NodePublicURL string
	AuthMode      string
	// Shared signer is opt-in because this node can also mint writer tokens.
	ReaderOfflineSharedSigner bool
	OfflineDurableBearer      bool
	AuthSourceID              string
	LegacyMemberControlSource string
	AuthSnapshotReserveBytes  int64
	AuthSnapshotBudget        int
	DefaultTimeout            time.Duration
	PollMaxTimeout            time.Duration
	// ActionSyncWait bounds how long the HTTP Actions facade waits for a
	// queued shell/child MCP operation before returning a durable job handle.
	// Tool/command timeout remains an independent argument.
	ActionSyncWait time.Duration

	// ShutdownGrace bounds the graceful HTTP shutdown after ctx cancel
	// (SIGTERM). The primary writer raises it above the longest in-flight
	// long-poll (shell_queue_long_poll_seconds, default 55s) so a planned
	// socket-handoff stop finishes active requests instead of resetting them
	// into client-visible errors. Zero keeps the legacy 10s.
	ShutdownGrace time.Duration
	// SchemaContractValidation makes schema version/digest admission an explicit
	// opt-in. It stays false by default so relay calls never depend on metadata.
	SchemaContractValidation bool
	OutputDir                string
	PublicOrigin             string
	MCPResource              string
	// LegacyPublicOrigins is an explicit migration allowlist for previously
	// issued OAuth/JWT origins/resources. It never enables wildcard matching.
	LegacyPublicOrigins []string
	AdminPassword       string
	OAuthClientSecret   string
	OAuthKeyID          string
	EnvFile             string
	// OAuthAllowedRedirects contains exact, operator-provisioned HTTPS callbacks.
	OAuthAllowedRedirects    []string
	OAuthPermissiveRedirects bool
	OAuthPermissiveResources bool
	// RelaxAuthChecks is an emergency compatibility switch. It preserves
	// cryptographic token verification and key lookup while temporarily
	// skipping claim/expiry/PKCE checks during ingress auth-state recovery.
	RelaxAuthChecks bool
	// DebugLowSecurity is an explicitly enabled developer aid. It enables the
	// existing compatibility auth mode and lets a signed ShellMCP enrollment
	// complete without a click.
	DebugLowSecurity           bool
	AuthLogSecrets             bool
	AuthRateLimit              int
	BridgeKey                  string
	LegacyCtlTokenDeadline     time.Time
	Now                        func() time.Time
	RegistryStateFile          string
	FailoverConfigFile         string
	FailoverStateFile          string
	FailoverReclaimCommandFile string
	InstructionContextRequired bool
	InstructionSessionReceipts bool
	StartupInstructionsFile    string
	BootstrapLHCPath           string
	DisableLHC                 bool
	StartupInstructions        string
	BrandedInstructions        bool
	InstructionSetsStateFile   string
	VirtualMCPStateFile        string
	NetworkProxyStateFile      string
	NetworkProxyRelayKeyFile   string
	NetworkProxyRelayRevokeURL string
	NetworkProxyRelayURL       string
	WebhookConfigFile          string
	WebhookStateFile           string
	AuditStateFile             string
	SecurityStateFile          string
	TelemetryStateFile         string
	TelemetryOTLPEndpoint      string
	SecretStoreDir             string
	SecretStoreKeyFile         string
	SecretIngressStateFile     string
	SecretIngressTTL           time.Duration
	BitwardenSecretRef         string
	BitwardenIdentityURL       string
	BitwardenAPIURL            string
	WebhookRoutes              []WebhookRoute
	ExistingMCPBearers         map[string]string
}

func FromEnv() Config {
	port := env("GPTADMIN_HUB_PORT", env("HUB_PORT", env("PORT", "9001")))
	// Keep the installer/legacy HUB_BIND input while failing closed to the
	// loopback interface when no explicit deployment host is configured. Public
	// HAOS/failover deployments set HUB_HOST explicitly at their boundary.
	host := env("GPTADMIN_HUB_HOST", env("HUB_HOST", env("HUB_BIND", "127.0.0.1")))
	root := env("GPTADMIN_ROOT", ".")
	cfgDir := env("GPTADMIN_CONFIG_DIR", filepath.Join(root, "config"))
	defTimeout := secondsEnv("MCP_RELAY_DEFAULT_TIMEOUT", 30)
	pollTimeout := 0
	if raw := strings.TrimSpace(os.Getenv("MCP_RELAY_POLL_MAX_TIMEOUT")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 5 || value > 120 {
			pollTimeout = -1
		} else {
			pollTimeout = value
		}
	}
	actionSyncWaitMS := positiveIntEnv("GPTADMIN_ACTION_SYNC_WAIT_MS", 2000)
	shutdownGrace := secondsEnv("GPTADMIN_SHUTDOWN_GRACE_SECS", 10)
	if shutdownGrace < 5 || shutdownGrace > 120 {
		shutdownGrace = 10
	}
	secretTTL := secondsEnv("GPTADMIN_SECRET_INGRESS_TTL", 15*60)
	if secretTTL < 60 || secretTTL > 3600 {
		secretTTL = 15 * 60
	}
	cfg := Config{
		BezHookEnabled:             os.Getenv("GPTADMIN_BEZHOOK_ENABLED"),
		ApprovalInbox:              env("GPTADMIN_APPROVAL_INBOX", "") == "1",
		Addr:                       host + ":" + port,
		ConfigDir:                  cfgDir,
		MeshMode:                   env("GPTADMIN_MESH_MODE", "ordered"),
		OrderedConfigFile:          env("GPTADMIN_ORDERED_CONFIG_FILE", filepath.Join(cfgDir, "ordered.json")),
		QuorumConfigFile:           env("GPTADMIN_QUORUM_CONFIG_FILE", ""),
		PublicDir:                  env("GPTADMIN_PUBLIC_DIR", filepath.Join(root, "public")),
		ArtifactDir:                env("GPTADMIN_ARTIFACT_DIR", filepath.Join(root, "build")),
		CtlToken:                   env("CTL_TOKEN", env("GPTADMIN_CTL_TOKEN", "")),
		RelayAgentToken:            env("MCP_RELAY_AGENT_TOKEN", env("GPTADMIN_MCP_RELAY_AGENT_TOKEN", "")),
		ShellToken:                 env("SHELL_TOKEN", env("SHELLMCP_TOKEN", "")),
		NodePeersJSON:              env("GPTADMIN_NODE_PEERS", ""),
		FleetTransferAllowlistJSON: env("GPTADMIN_FLEET_TRANSFER_ALLOWLIST", ""),
		FleetTransferDenylistJSON:  env("GPTADMIN_FLEET_TRANSFER_DENYLIST", ""),
		MeshCoreSocket:             env("GPTADMIN_MESH_CORE_SOCKET", ""),
		MeshCoreHostID:             env("GPTADMIN_MESH_CORE_HOST_ID", ""),
		NodeIdentityFile:           env("GPTADMIN_NODE_IDENTITY", ""),
		NodeSeedURL:                strings.TrimRight(env("GPTADMIN_NODE_SEED", ""), "/"),
		NodeWriterConnectTo:        strings.TrimSpace(env("GPTADMIN_NODE_WRITER_CONNECT_TO", "")),
		NodeHeartbeatInterval:      nodeMemberHeartbeatIntervalFromEnv(),
		PartialBytes:               positiveIntEnv("GPTADMIN_PARTIAL_BYTES", 64<<10),
		NodePublicURL:              normalizePublicURL(env("GPTADMIN_NODE_PUBLIC_URL", "")),
		AuthMode:                   strings.ToLower(strings.TrimSpace(env("GPTADMIN_AUTH_MODE", "legacy"))),
		ReaderOfflineSharedSigner:  truthyString(env("GPTADMIN_READER_OFFLINE_SHARED_SIGNER", "0")),
		OfflineDurableBearer:       truthyString(env("GPTADMIN_OFFLINE_DURABLE_BEARER", "0")),
		StandaloneAutoTrust:        truthyString(env("GPTADMIN_STANDALONE", "0")),
		OperationSequenceV1:        truthyString(env("GPTADMIN_OPERATION_SEQUENCE_V1", "0")),
		AuthSourceID:               strings.TrimSpace(env("GPTADMIN_AUTH_SOURCE_ID", "")),
		LegacyMemberControlSource:  strings.TrimSpace(env("GPTADMIN_LEGACY_MEMBER_CONTROL_SOURCE_ID", "")),
		AuthSnapshotReserveBytes:   authSnapshotReserveFromEnv(),
		AuthSnapshotBudget:         positiveIntEnv("GPTADMIN_AUTH_SNAPSHOT_MAX_BYTES", authSnapshotDefaultBudget),
		DefaultTimeout:             time.Duration(defTimeout) * time.Second,
		PollMaxTimeout:             time.Duration(pollTimeout) * time.Second,
		ActionSyncWait:             time.Duration(actionSyncWaitMS) * time.Millisecond,
		ShutdownGrace:              time.Duration(shutdownGrace) * time.Second,
		SchemaContractValidation:   truthyString(env("GPTADMIN_SCHEMA_CONTRACT_VALIDATION", "0")),
		OutputDir:                  env("GPTADMIN_OUTPUT_DIR", filepath.Join(cfgDir, "outputs")),
		PublicOrigin:               normalizePublicURL(env("PUBLIC_ORIGIN", "")),
		HTTPServiceHost:            strings.TrimSpace(env("GPTADMIN_HTTP_SERVICE_HOST", "")),
		MCPResource:                normalizePublicURL(env("MCP_RESOURCE", env("PUBLIC_ORIGIN", ""))),
		LegacyPublicOrigins:        parsePublicURLList(env("GPTADMIN_LEGACY_PUBLIC_ORIGINS", "")),
		AdminPassword:              env("ADMIN_PASSWORD", ""),
		OAuthClientSecret:          env("OAUTH_CLIENT_SECRET", ""),
		OAuthKeyID:                 env("GPTADMIN_JWT_KEY_ID", defaultJWTKeyID),
		EnvFile:                    env("GPTADMIN_ENV_FILE", "/etc/gptadmin/gptadmin.env"),
		OAuthAllowedRedirects:      parseExplicitOAuthRedirects(env("GPTADMIN_OAUTH_ALLOWED_REDIRECTS", "")),
		OAuthPermissiveRedirects:   truthyString(env("OAUTH_PERMISSIVE_REDIRECTS", "0")),
		OAuthPermissiveResources:   truthyString(env("OAUTH_PERMISSIVE_RESOURCES", "0")),
		RelaxAuthChecks:            truthyString(env("GPTADMIN_RELAX_AUTH_CHECKS", "0")),
		AuthLogSecrets:             truthyString(env("AUTH_LOG_SECRETS", "0")),
		AuthRateLimit:              positiveIntEnv("GPTADMIN_AUTH_RATE_LIMIT", 60),
		BridgeKey:                  env("MCP_BRIDGE_KEY", env("CTL_TOKEN", "")),
		LegacyCtlTokenDeadline:     time.Time{},
		Now:                        time.Now,
		RegistryStateFile:          env("GPTADMIN_REGISTRY_STATE_FILE", filepath.Join(cfgDir, "registry_state.json")),
		FailoverConfigFile:         env("GPTADMIN_FAILOVER_CONFIG_FILE", filepath.Join(cfgDir, "failover_config.json")),
		FailoverStateFile:          env("GPTADMIN_FAILOVER_STATE_FILE", filepath.Join(cfgDir, "failover_state.json")),
		FailoverReclaimCommandFile: env("GPTADMIN_FAILOVER_RECLAIM_COMMAND_FILE", filepath.Join(cfgDir, "failover_reclaim_command.json")),
		InstructionContextRequired: truthyString(env("GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED", "1")),
		InstructionSessionReceipts: truthyString(env("GPTADMIN_INSTRUCTION_SESSION_RECEIPTS", "1")),
		StartupInstructionsFile:    env("GPTADMIN_STARTUP_INSTRUCTIONS_FILE", filepath.Join(cfgDir, "startup_instructions.md")),
		BootstrapLHCPath:           env("GPTADMIN_BOOTSTRAP_LHC_PATH", ""),
		DisableLHC:                 truthyString(env("GPTADMIN_DISABLE_LHC", "0")),
		StartupInstructions:        env("GPTADMIN_STARTUP_INSTRUCTIONS", ""),
		BrandedInstructions:        os.Getenv("GPTADMIN_INSTRUCTION_EDITION") == "bezhands",
		InstructionSetsStateFile:   env("GPTADMIN_INSTRUCTION_SETS_STATE_FILE", filepath.Join(cfgDir, "instruction_sets_state.json")),
		VirtualMCPStateFile:        env("GPTADMIN_VIRTUAL_MCP_STATE_FILE", filepath.Join(cfgDir, virtualMCPStateFilename)),
		NetworkProxyStateFile:      env("GPTADMIN_NETWORK_PROXY_STATE_FILE", filepath.Join(cfgDir, "network_proxy_state.json")),
		NetworkProxyRelayKeyFile:   env("GPTADMIN_NETWORK_PROXY_RELAY_KEY_FILE", ""),
		NetworkProxyRelayRevokeURL: strings.TrimRight(env("GPTADMIN_NETWORK_PROXY_RELAY_REVOKE_URL", ""), "/"),
		NetworkProxyRelayURL:       strings.TrimRight(env("GPTADMIN_NETWORK_PROXY_RELAY_URL", ""), "/"),
		WebhookConfigFile:          env("GPTADMIN_WEBHOOK_CONFIG_FILE", filepath.Join(cfgDir, "webhooks.json")),
		WebhookStateFile:           env("GPTADMIN_WEBHOOK_STATE_FILE", filepath.Join(cfgDir, "webhook_state.json")),
		AuditStateFile:             env("GPTADMIN_AUDIT_STATE_FILE", filepath.Join(cfgDir, "audit.jsonl")),
		SecurityStateFile:          env("GPTADMIN_SECURITY_STATE_FILE", filepath.Join(cfgDir, securityStateFilename)),
		TelemetryStateFile:         env("GPTADMIN_TELEMETRY_STATE_FILE", filepath.Join(cfgDir, telemetryStateFilename)),
		TelemetryOTLPEndpoint:      env("GPTADMIN_OTLP_ENDPOINT", ""),
		SecretStoreDir:             env("GPTADMIN_SECRET_STORE_DIR", filepath.Join(cfgDir, "secrets")),
		SecretStoreKeyFile:         env("GPTADMIN_SECRET_STORE_KEY_FILE", filepath.Join(cfgDir, "secret-store.key")),
		SecretIngressStateFile:     env("GPTADMIN_SECRET_INGRESS_STATE_FILE", filepath.Join(cfgDir, "secrets", "requests.json")),
		SecretIngressTTL:           time.Duration(secretTTL) * time.Second,
		BitwardenSecretRef:         strings.TrimSpace(env("GPTADMIN_BITWARDEN_SECRET", "")),
		ExistingMCPBearers:         configuredMCPBearerEnv(),
	}
	cfg.OperationSequenceExecutorPins = parseSequenceExecutorPins(os.Getenv("GPTADMIN_OPERATION_SEQUENCE_EXECUTOR_PINS"))
	cfg.OriginalRoutesFile = os.Getenv("GPTADMIN_ORIGINAL_ROUTES_FILE")
	cfg.DebugLowSecurity = truthyString(env("DEBUG_VERIFY_WORK_LOW_SECURITY_MODE", "0"))
	normalizeDebugVerifyWorkLowSecurityMode(&cfg)
	return cfg
}

func normalizeDebugVerifyWorkLowSecurityMode(cfg *Config) {
	if !cfg.DebugLowSecurity {
		return
	}
	// This is deliberately an alias for the tested compatibility path: unknown
	// keys and invalid signatures remain rejected, while claims, expiry and PKCE
	// checks are relaxed for the developer flow.
	cfg.RelaxAuthChecks = true
	cfg.OAuthPermissiveRedirects = true
	cfg.OAuthPermissiveResources = true
}

func configuredMCPBearerEnv() map[string]string {
	values := map[string]string{}
	for _, pair := range os.Environ() {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || !strings.HasPrefix(name, "GPTADMIN_") || !strings.HasSuffix(name, "_MCP_BEARER") {
			continue
		}
		if value = strings.TrimSpace(value); value != "" {
			values[name] = value
		}
	}
	return values
}

func env(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

func secondsEnv(k string, d int) int {
	v, err := strconv.Atoi(env(k, ""))
	if err != nil || v <= 0 {
		return d
	}
	return v
}

func positiveIntEnv(k string, d int) int {
	v, err := strconv.Atoi(env(k, ""))
	if err != nil || v <= 0 {
		return d
	}
	return v
}

func truthyString(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func (s *Server) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) legacyCtlTokenAllowed() bool { return true }

func (s *Server) markLegacyCtlToken(w http.ResponseWriter) {
	w.Header().Set("Deprecation", "true")
	if !s.cfg.LegacyCtlTokenDeadline.IsZero() {
		w.Header().Set("Sunset", s.cfg.LegacyCtlTokenDeadline.UTC().Format(http.TimeFormat))
	}
}

type Agent struct {
	AgentID      string         `json:"agent_id"`
	Name         string         `json:"name"`
	Label        string         `json:"label,omitempty"`
	Kind         string         `json:"kind"`
	Transport    string         `json:"transport"`
	Status       string         `json:"status"`
	LastSeen     float64        `json:"last_seen"`
	RegisteredAt float64        `json:"registered_at,omitempty"`
	FirstSeen    float64        `json:"first_seen,omitempty"`
	OfflineSince float64        `json:"offline_since,omitempty"`
	StaleSince   float64        `json:"stale_since,omitempty"`
	Capabilities []string       `json:"capabilities"`
	Meta         map[string]any `json:"meta,omitempty"`
}

const defaultStaleMCPRetentionDays = 30

type hubSettingDefinition struct {
	Key             string   `json:"key"`
	Type            string   `json:"type"`
	Category        string   `json:"category"`
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	Default         any      `json:"default"`
	Minimum         *int     `json:"minimum,omitempty"`
	Maximum         *int     `json:"maximum,omitempty"`
	Unit            string   `json:"unit,omitempty"`
	Options         []string `json:"options,omitempty"`
	RestartRequired bool     `json:"restart_required"`
	Secret          bool     `json:"secret"`
	Advanced        bool     `json:"advanced"`
	Dangerous       bool     `json:"dangerous"`
	ReadOnly        bool     `json:"read_only"`
	Order           int      `json:"order"`
	VisibleWhen     any      `json:"visible_when,omitempty"`
}

type hubSettings struct {
	Values map[string]any `json:"values"`
}

type settingsRevision struct {
	Revision int64          `json:"revision"`
	Time     string         `json:"time"`
	Actor    string         `json:"actor"`
	Source   string         `json:"source"`
	Changes  map[string]any `json:"changes"`
	Values   map[string]any `json:"values"`
}

type agentCleanupPolicy struct {
	Protected     bool `json:"protected"`
	NeverDelete   bool `json:"never_delete"`
	RetentionDays int  `json:"retention_days,omitempty"`
}

type agentTombstone struct {
	AgentID      string             `json:"agent_id"`
	Name         string             `json:"name"`
	Kind         string             `json:"kind"`
	LastSeen     float64            `json:"last_seen"`
	DeletedAt    float64            `json:"deleted_at"`
	DeleteReason string             `json:"delete_reason"`
	Policy       agentCleanupPolicy `json:"policy"`
}

func intPtr(v int) *int { return &v }

var hubSettingRegistry = []hubSettingDefinition{
	{Key: "preferred_slots", Type: "object", Category: "mcp_registry", Title: "Preferred providers", Description: "Global defaults and per-shell overrides. Preferences grant no permissions.", Default: map[string]any{}, Order: 3},
	{Key: meshCommandRoutesKey, Type: "object", Category: "transport", Title: "Команды через meshd", Description: "Соответствие shell:<имя> и mesh-идентификатора узла. Команды такому исполнителю идут через meshd (напрямую или через релей); если поток не открылся, используется прежний маршрут WebSocket или HTTPS. Пустой объект выключает маршрут.", Default: map[string]any{}, Advanced: true, Order: 45},
	{Key: "public_app_bindings", Type: "object", Category: "mcp_registry", Title: "Public app bindings", Description: "Map public slugs to exact child MCP IDs; edit using the native settings_set API with expected_revision.", Default: map[string]any{}, Advanced: true, ReadOnly: true, Order: 4},
	{Key: connectionToolListsSetting, Type: "object", Category: "mcp_registry", Title: "Tool list per connection", Description: "Shorten tools/list for one connection: {\"<connection id from access_clients list>\": [\"discover\", \"schema\", \"exec\", \"job\"]}. Presentation only; permissions do not change. Edit with settings_set and expected_revision; {} restores the full list everywhere.", Default: map[string]any{}, Advanced: true, ReadOnly: true, Order: 5},
	{Key: "request_ttl_seconds", Type: "integer", Category: "jobs", Title: "Срок запроса", Description: "Максимальное время от постановки запроса, включая очередь и выполнение. После истечения — штатная отмена; история сохраняется. Перезапуск не продлевает срок.", Default: 10800, Minimum: intPtr(60), Maximum: intPtr(604800), Unit: "seconds", RestartRequired: false, Order: 15},
	{Key: "overflow_ranked_chunks", Type: "boolean", Category: "transport", Title: "Фрагменты больших результатов", Description: "Добавлять подходящие фрагменты к сохранённому результату exec.", Default: true, Advanced: true, Order: 51},
	{Key: "tool_output_verbose", Type: "boolean", Category: "transport", Title: "Подробные ответы инструментов", Description: "Включать служебные поля и полные обёртки execute/job. По умолчанию выключено; detail=full или compact меняет формат одного ответа без повторного выполнения.", Default: false, RestartRequired: false, Advanced: true, Order: 50},
	{Key: "exec_output_default_bytes", Type: "integer", Category: "transport", Title: "Default exec result bytes", Description: "Default output budget; a request may override it up to exec_output_max_bytes.", Default: codeModeDefaultOutBytes, Minimum: intPtr(256), Maximum: intPtr(codeModeMaxOutBytes), Unit: "bytes", Advanced: true, Order: 53},
	{Key: "exec_output_max_bytes", Type: "integer", Category: "transport", Title: "Maximum exec result bytes", Description: "Per-request output ceiling within the Hub safety envelope.", Default: codeModeMaxOutBytes, Minimum: intPtr(256), Maximum: intPtr(codeModeMaxOutBytes), Unit: "bytes", Advanced: true, Order: 54},
	{Key: "job_output_default_bytes", Type: "integer", Category: "transport", Title: "Default job result bytes", Description: "Output budget of one compact job answer. A longer result shows its beginning and the next_call that continues it; detail=full returns everything.", Default: defaultJobOutputBytes, Minimum: intPtr(minJobOutputBytes), Maximum: intPtr(maxJobOutputBytes), Unit: "bytes", Advanced: true, Order: 54},
	{Key: "content_source_max_bytes", Type: "integer", Category: "transport", Title: "Maximum stored source", Description: "Maximum bytes per content source; takes effect when the content store opens.", Default: int(defaultExecContentLimits.MaxSourceBytes), Minimum: intPtr(1), Maximum: intPtr(64 << 20), Unit: "bytes", RestartRequired: true, Advanced: true, Order: 55},
	{Key: "content_total_max_bytes", Type: "integer", Category: "transport", Title: "Maximum stored content", Description: "Total content quota; takes effect when the content store opens.", Default: int(defaultExecContentLimits.MaxTotalBytes), Minimum: intPtr(1), Maximum: intPtr(256 << 20), Unit: "bytes", RestartRequired: true, Advanced: true, Order: 56},
	{Key: "content_max_sources", Type: "integer", Category: "transport", Title: "Maximum stored sources", Description: "Maximum content sources; takes effect when the content store opens.", Default: defaultExecContentLimits.MaxSources, Minimum: intPtr(1), Maximum: intPtr(1000), RestartRequired: true, Advanced: true, Order: 57},
	{Key: "content_ttl_seconds", Type: "integer", Category: "transport", Title: "Stored content lifetime", Description: "Content lifetime; takes effect when the content store opens.", Default: int(defaultExecContentLimits.TTL / time.Second), Minimum: intPtr(1), Maximum: intPtr(int(maxContentTTL / time.Second)), Unit: "seconds", RestartRequired: true, Advanced: true, Order: 58},
	{Key: "receipt_result_max_bytes", Type: "integer", Category: "transport", Title: "Durable receipt maximum", Description: "Maximum legacy durable receipt bytes.", Default: persistedResultLimit, Minimum: intPtr(256), Maximum: intPtr(contentMaxSourceBytes), Unit: "bytes", Advanced: true, Order: 59},
	{Key: "receipt_string_max_bytes", Type: "integer", Category: "transport", Title: "Durable receipt string maximum", Description: "Maximum legacy durable receipt string tail.", Default: persistedStringLimit, Minimum: intPtr(1), Maximum: intPtr(contentMaxSourceBytes), Unit: "bytes", Advanced: true, Order: 60},
	{Key: "receipt_spill_preview_bytes", Type: "integer", Category: "transport", Title: "Durable spilled preview", Description: "Maximum per-stream spilled output preview in legacy receipts.", Default: persistedSpillPreviewLimit, Minimum: intPtr(1), Maximum: intPtr(contentMaxSourceBytes), Unit: "bytes", Advanced: true, Order: 61},
	{Key: "context_hints_disabled", Type: "string", Category: "transport", Title: "Отключённые контекстные подсказки", Description: "Список имён plugin через запятую, для которых Hub не доставляет контекстные подсказки.", Default: "", RestartRequired: false, Advanced: true, Order: 52},
	{Key: "mcp_auto_cleanup_enabled", Type: "boolean", Category: "mcp_registry", Title: "Автоочистка stale MCP", Description: "Автоматически удалять stale non-shell MCP по retention policy.", Default: true, RestartRequired: false, Order: 5},
	{Key: "stale_mcp_retention_days", Type: "integer", Category: "mcp_registry", Title: "Удаление stale MCP", Description: "Удалять stale non-shell MCP из registry после указанного срока.", Default: defaultStaleMCPRetentionDays, Minimum: intPtr(1), Maximum: intPtr(3650), Unit: "days", RestartRequired: false, Order: 10},
	{Key: "mcp_offline_after_seconds", Type: "integer", Category: "agent_lifecycle", Title: "Порог offline", Description: "Считать агент offline, если Hub не видел poll/heartbeat дольше этого времени.", Default: 90, Minimum: intPtr(15), Maximum: intPtr(86400), Unit: "seconds", RestartRequired: false, Order: 10},
	{Key: "mcp_stale_after_seconds", Type: "integer", Category: "agent_lifecycle", Title: "Порог stale", Description: "Переводить offline агент в stale после этого возраста last_seen. Должен быть не меньше offline threshold.", Default: 3600, Minimum: intPtr(60), Maximum: intPtr(2592000), Unit: "seconds", RestartRequired: false, Order: 20},
	{Key: "completed_job_retention_hours", Type: "integer", Category: "jobs", Title: "Хранение завершённых jobs", Description: "Сколько часов сохранять завершённые shell/MCP jobs в persisted task state.", Default: 24, Minimum: intPtr(1), Maximum: intPtr(720), Unit: "hours", RestartRequired: false, Order: 10},
	{Key: "orphan_shell_job_min_age_seconds", Type: "integer", Category: "jobs", Title: "Минимальный возраст orphan shell job", Description: "Running shell job переводится в failed только после max(этого порога, requested timeout + 300 секунд).", Default: 900, Minimum: intPtr(300), Maximum: intPtr(86400), Unit: "seconds", RestartRequired: false, Order: 20},
	{Key: "audit_max_events", Type: "integer", Category: "audit", Title: "Audit events в памяти", Description: "Максимальное число последних audit events, удерживаемых Hub в памяти.", Default: 500, Minimum: intPtr(100), Maximum: intPtr(50000), Unit: "events", RestartRequired: false, Advanced: true, Order: 10},
	{Key: "vault_outbox_max_events", Type: "integer", Category: "audit", Title: "Secret audit backlog", Description: "Максимум ожидающих операций аудита секретов; при заполнении новые операции не выдаются исполнителю до освобождения места.", Default: 10000, Minimum: intPtr(1), Maximum: intPtr(100000), Unit: "events", RestartRequired: false, Advanced: true, Order: 11},
	{Key: "shell_queue_long_poll_seconds", Type: "integer", Category: "transport", Title: "Shell queue long-poll", Description: "Long-poll timeout для ShellMCP; явный MCP_RELAY_POLL_MAX_TIMEOUT сохраняется как дополнительный потолок и передаётся исполнителю при конфликте.", Default: 55, Minimum: intPtr(5), Maximum: intPtr(120), Unit: "seconds", RestartRequired: false, Order: 10},
	{Key: "file_transfer_chunk_bytes", Type: "integer", Category: "transport", Title: "File transfer chunk", Description: "Maximum bytes per transfer chunk for compatible executors.", Default: transferlimits.DefaultChunkBytes, Minimum: intPtr(transferlimits.MinChunkBytes), Maximum: intPtr(transferlimits.MaxChunkBytes), Unit: "bytes", RestartRequired: false, Order: 50},
	{Key: "file_transfer_concurrency", Type: "integer", Category: "transport", Title: "Concurrent file transfers", Description: "Maximum open file transfers per compatible executor.", Default: transferlimits.DefaultConcurrency, Minimum: intPtr(1), Maximum: intPtr(transferlimits.MaxConcurrency), RestartRequired: false, Order: 60},
	{Key: "file_transfer_expiry_seconds", Type: "integer", Category: "transport", Title: "File transfer expiry", Description: "Lifetime of newly opened transfers on compatible executors.", Default: transferlimits.DefaultExpirySeconds, Minimum: intPtr(transferlimits.MinExpirySeconds), Maximum: intPtr(transferlimits.MaxExpirySeconds), Unit: "seconds", RestartRequired: false, Order: 70},
	{Key: "shell_queue_retry_seconds", Type: "integer", Category: "transport", Title: "Retry после ошибки poll", Description: "Пауза ShellMCP после ошибки long-poll до следующей попытки.", Default: 5, Minimum: intPtr(1), Maximum: intPtr(300), Unit: "seconds", RestartRequired: false, Order: 20},
	{Key: connectionRightsTTLSetting, Type: "integer", Category: "agent_lifecycle", Title: "Отозванный доступ без связи с ведущим", Description: "Сколько часов узел, отрезанный от ведущего, ещё может принимать отозванное за это время подключение. При связи отзыв доходит примерно за минуту. Для OAuth не дольше срока токена (12 часов); для постоянных токенов срок проверяет исполнитель с заданным SHELLMCP_CONNECTION_RIGHTS_KEY. Задаётся на каждом узле, который может стать ведущим.", Default: 24, Minimum: intPtr(1), Maximum: intPtr(720), Unit: "hours", RestartRequired: false, Order: 30},
	{Key: "shell_spool_retention_hours", Type: "integer", Category: "storage", Title: "Хранение spool/output", Description: "Срок ответов до 64 KB. Более длинный ответ хранится меньше: 1 MB 18 часов при сроке 72 часа, 50 MB 2,5 часа, но не меньше часа. Отметка о выполненной команде остаётся на весь срок.", Default: 72, Minimum: intPtr(1), Maximum: intPtr(2160), Unit: "hours", RestartRequired: false, Order: 10},
	{Key: "shell_storage_max_mb", Type: "integer", Category: "storage", Title: "Максимум ShellMCP storage", Description: "Общий лимит spool/outbox/audit/backups. 0 = автоматически min(5% filesystem, 500 MB). Пятая часть всегда остаётся резервным копиям файлов, две пятых истории команд. Журнал вызовов считается отдельно.", Default: 0, Minimum: intPtr(0), Maximum: intPtr(10240), Unit: "MB", RestartRequired: false, Advanced: true, Order: 20},
	{Key: "call_journal_enabled", Type: "boolean", Category: "storage", Title: "Журнал вызовов", Description: "Каждая машина хранит у себя, что её просили выполнить: команду или аргументы, кто, когда и чем кончилось. Выключение не удаляет уже записанное. Переменная SHELLMCP_CALL_JOURNAL на машине важнее.", Default: true, RestartRequired: false, Order: 21},
	{Key: "call_journal_max_mb", Type: "integer", Category: "storage", Title: "Размер журнала вызовов на машине", Description: "Сжатые файлы сверх этого размера удаляются, начиная со старых. 0 = автоматически 250 MB, на маленьком диске 2,5% его объёма. Своя папка и размер для одной машины: SHELLMCP_CALL_JOURNAL_DIR и SHELLMCP_CALL_JOURNAL_MAX_MB.", Default: 0, Minimum: intPtr(0), Maximum: intPtr(1 << 20), Unit: "MB", RestartRequired: false, Order: 22},
	{Key: "shell_outbox_backoff_base_seconds", Type: "integer", Category: "transport", Title: "Outbox backoff base", Description: "Базовая задержка экспоненциального retry отправки результатов ShellMCP.", Default: 5, Minimum: intPtr(1), Maximum: intPtr(600), Unit: "seconds", RestartRequired: false, Advanced: true, Order: 30},
	{Key: "shell_outbox_backoff_cap_seconds", Type: "integer", Category: "transport", Title: "Outbox backoff cap", Description: "Максимальная задержка retry outbox ShellMCP.", Default: 600, Minimum: intPtr(1), Maximum: intPtr(3600), Unit: "seconds", RestartRequired: false, Advanced: true, Order: 40},
	{Key: "fleet_auto_update_enabled", Type: "boolean", Category: "self_repair", Title: "Fleet self-repair", Description: "Разрешить ShellMCP автоматически выравниваться до desired GitHub release через Hub policy.", Default: true, RestartRequired: false, Order: 10},
	{Key: "fleet_desired_build_version", Type: "integer", Category: "self_repair", Title: "Desired fleet build", Description: "Желаемый build_version ShellMCP. 0 = текущая release-версия Hub.", Default: 0, Minimum: intPtr(0), Maximum: intPtr(1000000000), Unit: "build", RestartRequired: false, Advanced: true, Order: 20},
}

func defaultHubSettings() hubSettings {
	values := map[string]any{}
	for _, def := range hubSettingRegistry {
		values[def.Key] = def.Default
	}
	return hubSettings{Values: values}
}

type persistentRegistryState struct {
	SavedAt             float64                       `json:"saved_at"`
	BuildVersion        string                        `json:"build_version,omitempty"`
	GitCommit           string                        `json:"git_commit,omitempty"`
	Agents              map[string]Agent              `json:"agents"`
	RelayCredentials    map[string]string             `json:"relay_credentials,omitempty"`
	RelayEnrollments    map[string]relayEnrollment    `json:"relay_enrollments,omitempty"`
	LocalExecutorTokens map[string]string             `json:"local_executor_tokens,omitempty"`
	Settings            hubSettings                   `json:"settings"`
	SettingsRevision    int64                         `json:"settings_revision,omitempty"`
	SettingsHistory     []settingsRevision            `json:"settings_history,omitempty"`
	AgentPolicies       map[string]agentCleanupPolicy `json:"agent_policies,omitempty"`
	Tombstones          []agentTombstone              `json:"tombstones,omitempty"`
}

type relayEnrollment struct {
	AgentID     string `json:"agent_id"`
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
	Challenge   string `json:"challenge"`
}

type relayJob struct {
	pendingSealed         json.RawMessage
	pendingUnmaterialized bool
	CachedAt              float64        `json:"-"`
	RequestKey            string         `json:"request_key,omitempty"`
	Revision              int64          `json:"-"`
	OwnerID               string         `json:"owner_id,omitempty"`
	Caller                *taskCaller    `json:"caller,omitempty"`
	MachineID             string         `json:"machine_id,omitempty"`
	ID                    string         `json:"id"`
	AgentID               string         `json:"agent_id,omitempty"`
	TraceID               string         `json:"trace_id,omitempty"`
	TraceParent           string         `json:"traceparent,omitempty"`
	Method                string         `json:"method"`
	Params                map[string]any `json:"params,omitempty"`
	CreatedAt             float64        `json:"created_at"`
	StartedAt             float64        `json:"started_at,omitempty"`
	DoneAt                float64        `json:"completed_at,omitempty"`
	Status                string         `json:"status"`
	Result                map[string]any `json:"result,omitempty"`
	Error                 any            `json:"error,omitempty"`
	ParentTaskID          string         `json:"parent_task_id,omitempty"`
}

type shellControl struct {
	TaskID string
}

type shellJob struct {
	originalPush                bool
	originalCommand             []byte
	originalCommandStored       [32]byte
	sequenceAdmissionSelector   string
	nativeReceiptSealed         json.RawMessage
	drainOperation              string
	ClientKey                   string         `json:"-"`
	ClientOperation             bool           `json:"-"`
	ClientHistory               bool           `json:"-"`
	ClientMeta                  map[string]any `json:"-"`
	CancelPending               bool           `json:"-"`
	historyStreams              map[string][]byte
	echoLabels                  map[string]string // see vaultUses.echoLabels
	VaultUse                    *vaultUseRecord   `json:"-"`
	receiptRedactionSealed      json.RawMessage
	CopyRedactionVersion        int `json:"receipt_redaction_version,omitempty"`
	offlineShell                bool
	LocalExecutor               *localShellExecutorIdentity `json:"-"`
	ChildTaskPollOnly           bool                        `json:"-"`
	ReceiptTarget               string                      `json:"receipt_target,omitempty"`
	quorumPendingSealed         json.RawMessage
	quorumPendingDigest         [32]byte
	quorumPendingUnmaterialized bool
	callRequest                 callRequest
	CachedAt                    float64              `json:"-"`
	RequestKey                  string               `json:"request_key,omitempty"`
	Revision                    int64                `json:"-"`
	OwnerID                     string               `json:"owner_id,omitempty"`
	Caller                      *taskCaller          `json:"caller,omitempty"`
	MachineID                   string               `json:"machine_id,omitempty"`
	ID                          string               `json:"id"`
	Server                      string               `json:"server,omitempty"`
	TraceID                     string               `json:"trace_id,omitempty"`
	TraceParent                 string               `json:"traceparent,omitempty"`
	ToolName                    string               `json:"tool_name,omitempty"`
	Arguments                   map[string]any       `json:"arguments,omitempty"`
	Cmd                         string               `json:"cmd,omitempty"`
	DisplayCmd                  string               `json:"display_cmd,omitempty"`
	DisplayArguments            map[string]any       `json:"display_arguments,omitempty"`
	Cwd                         string               `json:"cwd,omitempty"`
	Timeout                     int                  `json:"timeout,omitempty"`
	Env                         map[string]any       `json:"env,omitempty"`
	SecretValues                []string             `json:"-"`
	CreatedAt                   float64              `json:"created_at"`
	StartedAt                   float64              `json:"started_at,omitempty"`
	DoneAt                      float64              `json:"completed_at,omitempty"`
	Status                      string               `json:"status"`
	Result                      any                  `json:"result,omitempty"`
	Error                       any                  `json:"error,omitempty"`
	ApprovalID                  string               `json:"approval_id,omitempty"`
	ApprovalActor               string               `json:"-"`
	ApprovalProfileID           string               `json:"-"`
	FilesystemACL               *filesystemACLPolicy `json:"filesystem_acl,omitempty"`
	ParentTaskID                string               `json:"parent_task_id,omitempty"`
}

type auditEvent struct {
	Time   string         `json:"time"`
	Name   string         `json:"name"`
	Fields map[string]any `json:"fields,omitempty"`
}

type approvalRequest struct {
	inboxAction     string
	ID              string    `json:"approval_id"`
	ProfileID       string    `json:"profile_id"`
	Actor           string    `json:"actor"`
	Target          string    `json:"target"`
	Tool            string    `json:"tool"`
	ArgumentsDigest string    `json:"arguments_digest"`
	CreatedAt       time.Time `json:"created_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	Status          string    `json:"status"`
}

type autonomousBudget struct {
	WindowStart time.Time
	Count       int
}

const (
	autonomousCallLimit  = 32
	autonomousWindowSize = 5 * time.Minute
)

type oauthCode struct {
	Created      time.Time
	Challenge    string
	ClientID     string
	ConnectionID string
	Alias        string
	RedirectURI  string
	Resource     string
	Scope        string
	State        string
	FirstGrant   bool
	Onboarding   *oauthOnboardingGrant
	Reconnect    *oauthReconnectChoice
}

// managedMCPToken is safe to marshal as inventory. TokenValue is serialized
// only by the private on-disk state envelope and the explicit owner read API.
type managedMCPToken struct {
	OwnerDelegate       string   `json:"owner_delegate,omitempty"`
	OwnerConsent        string   `json:"owner_consent,omitempty"`
	SecretSet           string   `json:"secret_set,omitempty"`
	InstructionOverride string   `json:"instruction_override,omitempty"`
	DisabledTools       []string `json:"disabled_tools,omitempty"`
	OAuthBindingID      string   `json:"oauth_binding_id,omitempty"`
	ConnectionID        string   `json:"connection_id,omitempty"`
	TokenValue          string   `json:"-"`
	OAuthRedirectDigest string   `json:"-"`
	BootstrapDigest     string   `json:"-"`
	BootstrapLabel      string   `json:"bootstrap_label,omitempty"`
	Role                string   `json:"role,omitempty"`
	ID                  string   `json:"id"`
	ClientID            string   `json:"client_id"`
	TokenDigest         string   `json:"token_digest,omitempty"`
	TokenKind           string   `json:"token_kind,omitempty"`
	Issuer              string   `json:"issuer,omitempty"`
	Audience            string   `json:"audience,omitempty"`
	Status              string   `json:"status,omitempty"`
	RedirectURIs        []string `json:"redirect_uris,omitempty"`
	Scope               string   `json:"scope"`
	AccessMode          string   `json:"access_mode,omitempty"`
	ProfileID           string   `json:"profile_id,omitempty"`
	ProfileVersion      int64    `json:"profile_version,omitempty"`
	BindingRevision     uint64   `json:"binding_revision,omitempty"`
	IssuedAt            int64    `json:"issued_at"`
	CreatedAt           int64    `json:"created_at,omitempty"`
	ExpiresAt           int64    `json:"expires_at"`
	RevokedAt           int64    `json:"revoked_at,omitempty"`
}

type managedMCPTokenState struct {
	Tokens map[string]managedMCPToken `json:"tokens"`
}

func stableManagedConnectionID(record managedMCPToken) string {
	if record.ConnectionID != "" {
		return record.ConnectionID
	}
	return record.ID
}

type authRateWindow struct {
	Started time.Time
	Count   int
}

type idempotencyEntry struct {
	Key           string
	Fingerprint   string
	CreatedAt     time.Time
	Done          chan struct{}
	JobID         string
	Caller        *taskCaller
	FilesystemACL *filesystemACLPolicy
	Response      map[string]any
	Status        int
}

type Server struct {
	originalSenders           map[string]*originalSender
	durableProbeDiagnostic    durableProbeDiagnostic
	sequenceAdmissionBindings *sequenceAdmissionSnapshot
	sequenceStartupErr        error
	unanswered                *unansweredOperations

	stoppingPolls        bool            // guarded by mu
	drainingPolls        bool            // guarded by mu
	stopSubscriptions    <-chan struct{} // set before serving; ordinary calls keep their shutdown grace
	schemaResources      mcpSchemaResourceCache
	instructionReceiptMu sync.Mutex
	instructionReceipts  map[string]instructionReceipt
	contextHintMu        sync.Mutex
	contextHintDelivered map[string]time.Time

	operationMu sync.Mutex
	operations  map[string]tokenOperation

	connectionMu          sync.Mutex
	connectionSessions    map[string]connectionSession
	connectionExpired     map[string]connectionSession
	managedMCPPersisted   map[string]managedMCPToken
	oauthClientsPersisted map[string]oauthClientMetadata
	cfg                   Config

	mu                            sync.Mutex
	toolSearchMu                  sync.Mutex
	toolSearches                  map[string]*toolSearchCacheEntry
	toolSearchClock               uint64
	toolSearchActive              int
	toolSearchClosed              bool
	memoryBudget                  *hubMemoryBudget
	contentMu                     sync.Mutex
	protectedReadMu               sync.Mutex
	contentStore                  *ContentStore
	contentEffectiveLimits        *ContentLimits
	authRateMu                    sync.Mutex
	cond                          *sync.Cond
	partials                      partialTable
	agents                        map[string]*Agent
	relayCredentials              map[string]string // SHA-256 digests keyed by agent_id; never retain raw credentials.
	relayEnrollments              map[string]relayEnrollment
	relayQueues                   map[string][]string
	relayJobs                     map[string]*relayJob
	shellQueues                   map[string][]string
	localExecutors                map[string]map[string]string
	memberPollRemoteNext          map[string]bool
	memberParkedPolls             map[string]*parkedPoll
	localExecutorTokens           map[string]string
	shellExecutorRebinds          map[string]shellExecutorRebind
	nodePeers                     map[string]nodePeerRoute
	nodePeersErr                  error
	remoteJobOwners               map[string]remoteJobOwner
	fleetTransferAllowlist        map[string]struct{}
	fleetTransferDenylist         map[string]struct{}
	fileShares                    fileShareStore
	fileShareExecutor             fileShareExecutor
	fileShareStreams              sync.Map
	fileShareActive               sync.Map
	exposures                     exposeStore
	exposeRuntime                 publisher.Runtime
	exposeTunnels                 exposeTunnels
	fleetTransferAllowlistErr     error
	meshCore                      *meshroute.Verifier
	meshCoreErr                   error
	ordered                       *orderedControl
	quorumNode                    *quorum.Node
	quorumPrivateTLS              *quorumPrivateTLS
	quorumPeers                   []quorum.Peer
	memberQuorumHubs              hubroute.Origins
	quorumClusterID               string
	quorumBootstrapperID          string
	quorumSnapshotMaxBytes        int64
	quorumSnapshotFreeReserve     int64
	quorumSnapshotDataDir         string
	quorumMode                    string
	quorumLegacyReopen            bool
	taskQuorumMu                  sync.Mutex
	taskQuorumReplayMu            sync.Mutex
	taskQuorumReplay              taskQuorumReplay
	taskQuorumDBMu                sync.RWMutex
	quorumControlDBMu             sync.RWMutex
	quorumAuthorityLoadMu         sync.Mutex
	quorumAuthorityTerm           atomic.Uint64
	quorumAuthorityLoadedRevision uint64
	quorumAuthorityLoadedLeader   string
	quorumAuthorityActiveWriter   atomic.Bool
	taskQuorumPending             map[[32]byte]uint64
	quorumAuthorityWrites         sync.RWMutex
	taskQuorumBaselineSeeding     atomic.Bool
	taskQuorumInitialTaskReplay   atomic.Bool
	nodePeerClient                *http.Client
	meshRouter                    *meshlink.Router
	meshHubSocket                 string
	nodePeerPinnedClients         map[nodePeerRoute]*http.Client
	nodeBearerAdmissionClient     *http.Client
	nodeBearerAdmissionSlots      chan struct{}
	nodeBearerCache               nodeBearerCache
	connectionRights              connectionRightsState
	nodeConns                     *nodeConnRegistry
	membershipMu                  sync.Mutex
	membershipStopOnce            sync.Once
	membershipStop                chan struct{}
	membershipDone                sync.WaitGroup
	memberAuthRefreshMu           sync.Mutex
	memberAuthRefreshDone         chan struct{}
	membershipLoadErr             error
	nodeIdentity                  *nodeIdentity
	membership                    *nodeMembershipState
	membershipView                *nodeMembershipView
	membershipRoutes              map[string]nodePeerRoute
	membershipRouteMeta           map[string]map[string]any
	authMu                        sync.RWMutex
	authState                     authSnapshotState
	admissionState                atomic.Pointer[orderedObservation]
	admissionCommitting           atomic.Pointer[orderedObservation]
	stateLocks                    lockWatch
	taskWriter                    atomic.Pointer[taskWriter]
	authInitialized               bool
	authLocalID                   string
	authRuntimeLock               *flock.Flock
	shellControls                 map[string][]shellControl
	historyReads                  map[string]*historyRead
	pendingShellRefreshes         map[string]*pendingShellRefresh
	shellJobs                     map[string]*shellJob
	drainRoutes                   map[string]string
	taskOwner                     *taskOwner
	taskRuntimeClosed             bool
	taskRuntimeStop               chan struct{}
	idempotency                   map[string]*idempotencyEntry
	oauthCodes                    map[string]oauthCode
	oauthSubmissions              map[string]*oauthSubmission
	oauthReconnectUsed            map[string]int64
	oauthGrantMu                  sync.Mutex
	managedMCP                    map[string]managedMCPToken
	oauthClients                  map[string]oauthClientMetadata
	accessProfiles                map[string]AccessProfile
	danglingAccessProfiles        atomic.Pointer[[]string]
	approvals                     map[string]*approvalRequest
	autonomous                    map[string]*autonomousBudget
	security                      securitySettings
	securityPath                  string
	webauthnState                 webAuthnState
	credentialWrite               sync.Mutex
	push                          inboxPush
	webauthnPath                  string
	webauthnSessions              map[string]webAuthnSession
	telemetry                     telemetryState
	telemetryPath                 string
	telemetryExporter             *telemetryExporter
	secretStore                   *SecretStore
	secretStoreErr                error
	bitwarden                     *bitwardenSync
	typedSecrets                  typedSecrets
	audit                         []auditEvent
	authRate                      map[string]authRateWindow
	failover                      FailoverConfig

	updateStatePath     string
	updateLockPath      string
	updateLauncher      *UpdateLauncher
	networkProxy        *NetworkProxyController
	cloudOSRegistry     *cloudos.Registry
	cloudOSTunnel       cloudos.TunnelManager
	networkProxyOffers  *networkProxyOfferBroker
	webhookRoutes       map[string]WebhookRoute
	webhookJobs         map[string]*webhookJob
	webhookDeliveries   map[string]*webhookDelivery
	webhookStateWriteMu sync.Mutex

	instructionMu      sync.RWMutex
	instructionWriteMu sync.Mutex
	instructionSet     InstructionSet
	instructionSetsMu  sync.RWMutex
	instructionSets    map[string]InstructionSet
	virtualMCP         map[string]bool
	settings           hubSettings
	settingsRevision   int64
	settingsHistory    []settingsRevision
	agentPolicies      map[string]agentCleanupPolicy
	tombstones         []agentTombstone

	// Node drain state; drainMu guards admission and the in-flight counter.
	drainMu              sync.Mutex
	nodeDrainActive      bool
	nodeDrainReason      string
	nodeDrainSince       time.Time
	nodeDrainSubmissions int
	nodeRuntime          NodeRuntimeCounters
	handoff              *nodeHandoff
}

func New(cfg Config) *Server {
	if cfg.MeshMode == "ordered" {
		cfg.LegacyQuorumConfigFile = cfg.QuorumConfigFile
		cfg.QuorumConfigFile = ""
	}
	if cfg.AuthSnapshotReserveBytes == 0 {
		cfg.AuthSnapshotReserveBytes = authSnapshotDefaultReserve
	}
	if cfg.AuthSnapshotBudget == 0 {
		cfg.AuthSnapshotBudget = authSnapshotDefaultBudget
	}
	// Direct Config construction must use the same issuer/resource wire
	// contract as FromEnv and the CLI token issuer.
	cfg.PublicOrigin = normalizePublicURL(cfg.PublicOrigin)
	cfg.MCPResource = normalizePublicURL(cfg.MCPResource)
	cfg.LegacyPublicOrigins = normalizePublicURLList(cfg.LegacyPublicOrigins)
	if cfg.ActionSyncWait <= 0 {
		cfg.ActionSyncWait = 2 * time.Second
	}
	if cfg.ActionSyncWait > 10*time.Second {
		cfg.ActionSyncWait = 10 * time.Second
	}
	normalizeDebugVerifyWorkLowSecurityMode(&cfg)
	if cfg.AuthRateLimit <= 0 {
		cfg.AuthRateLimit = 60
	}
	webhookRoutes := append([]WebhookRoute(nil), cfg.WebhookRoutes...)
	if loadedRoutes, err := loadWebhookRoutes(cfg.WebhookConfigFile); err != nil {
		log.Printf("webhook config load failed path=%s err=%v", cfg.WebhookConfigFile, err)
	} else {
		webhookRoutes = append(webhookRoutes, loadedRoutes...)
	}
	if err := validateWebhookRoutes(webhookRoutes); err != nil {
		log.Printf("webhook config rejected path=%s err=%v", cfg.WebhookConfigFile, err)
		webhookRoutes = nil
	}
	securityPath := cfg.SecurityStateFile
	if securityPath == "" && cfg.ConfigDir != "" {
		securityPath = filepath.Join(cfg.ConfigDir, securityStateFilename)
	}
	securityKey := firstNonEmpty(cfg.AdminPassword, cfg.OAuthClientSecret, cfg.CtlToken, "gptadmin-security-state")
	security, err := loadSecuritySettings(securityPath, securityKey)
	if err != nil {
		log.Printf("security settings load failed path=%s err=%v", securityPath, err)
		security = defaultSecuritySettings()
	}
	telemetryPath := cfg.TelemetryStateFile
	if telemetryPath == "" && cfg.ConfigDir != "" {
		telemetryPath = filepath.Join(cfg.ConfigDir, telemetryStateFilename)
	}
	telemetry, err := loadTelemetryState(telemetryPath)
	if err != nil {
		log.Printf("telemetry state load failed path=%s err=%v", telemetryPath, err)
		telemetry = defaultTelemetryState()
	}
	telemetryExporter, err := newTelemetryExporter(cfg.TelemetryOTLPEndpoint)
	if err != nil {
		log.Printf("OTLP telemetry disabled: %v", err)
	}
	webauthnPath := ""
	if cfg.ConfigDir != "" {
		webauthnPath = filepath.Join(cfg.ConfigDir, webAuthnStateFilename)
	}
	webauthnState, err := loadWebAuthnState(webauthnPath)
	if err != nil {
		log.Printf("webauthn state load failed path=%s err=%v", webauthnPath, err)
		webauthnState = defaultWebAuthnState()
	}
	s := &Server{
		taskRuntimeStop:   make(chan struct{}),
		nodeConns:         newNodeConnRegistry(),
		fileShares:        fileShareStore{path: filepath.Join(cfg.ConfigDir, "file-shares.json")},
		exposures:         exposeStore{path: filepath.Join(cfg.ConfigDir, "exposures.json")},
		cfg:               cfg,
		agents:            map[string]*Agent{},
		relayCredentials:  map[string]string{},
		relayEnrollments:  map[string]relayEnrollment{},
		relayQueues:       map[string][]string{},
		relayJobs:         map[string]*relayJob{},
		remoteJobOwners:   map[string]remoteJobOwner{},
		shellQueues:       map[string][]string{},
		shellControls:     map[string][]shellControl{},
		shellJobs:         map[string]*shellJob{},
		idempotency:       map[string]*idempotencyEntry{},
		oauthCodes:        map[string]oauthCode{},
		oauthSubmissions:  map[string]*oauthSubmission{},
		managedMCP:        map[string]managedMCPToken{},
		oauthClients:      map[string]oauthClientMetadata{},
		accessProfiles:    map[string]AccessProfile{},
		approvals:         map[string]*approvalRequest{},
		autonomous:        map[string]*autonomousBudget{},
		security:          security,
		securityPath:      securityPath,
		webauthnState:     webauthnState,
		webauthnPath:      webauthnPath,
		webauthnSessions:  map[string]webAuthnSession{},
		telemetry:         telemetry,
		telemetryPath:     telemetryPath,
		telemetryExporter: telemetryExporter,
		audit:             []auditEvent{},
		authRate:          map[string]authRateWindow{},
		webhookRoutes:     webhookRouteMap(webhookRoutes),
		webhookJobs:       map[string]*webhookJob{},
		webhookDeliveries: map[string]*webhookDelivery{},
		instructionSets:   map[string]InstructionSet{},
		virtualMCP:        map[string]bool{},
		cloudOSRegistry:   cloudos.NewRegistry(),
		cloudOSTunnel:     &cloudos.NoopTunnelManager{},
		settings:          defaultHubSettings(),
		settingsHistory:   []settingsRevision{},
		agentPolicies:     map[string]agentCleanupPolicy{},
		tombstones:        []agentTombstone{},
	}
	if cfg.PollMaxTimeout >= 5*time.Second && cfg.PollMaxTimeout <= 120*time.Second {
		s.settings.Values["shell_queue_long_poll_seconds"] = int(cfg.PollMaxTimeout / time.Second)
	}
	s.toolSearches = map[string]*toolSearchCacheEntry{}
	s.memoryBudget = &hubMemoryBudget{limit: hubManagedMemoryBudget}
	s.nodePeers, s.nodePeersErr = parseNodePeers(cfg.NodePeersJSON)
	s.fleetTransferAllowlist, s.fleetTransferAllowlistErr = parseFleetTransferAllowlist(cfg.FleetTransferAllowlistJSON)
	if s.fleetTransferAllowlistErr == nil {
		var err error
		s.fleetTransferDenylist, err = parseFleetTransferAllowlist(cfg.FleetTransferDenylistJSON)
		if err != nil {
			s.fleetTransferAllowlistErr = fmt.Errorf("invalid GPTADMIN_FLEET_TRANSFER_DENYLIST: %w", err)
		}
	}
	s.unanswered = newUnansweredOperations(cfg.ConfigDir)
	s.sequenceAdmissionBindings, s.sequenceStartupErr = startupSequenceAdmission(cfg)
	if s.sequenceStartupErr == nil && cfg.OriginalRoutesFile != "" {
		s.originalSenders, s.sequenceStartupErr = loadOriginalSenders(cfg)
	}
	if s.sequenceStartupErr != nil {
		return s
	}
	s.meshCore, s.meshCoreErr = meshroute.New(cfg.MeshCoreSocket, cfg.MeshCoreHostID)
	s.nodePeerClient = newNodePeerClient(cfg.DefaultTimeout + 10*time.Second)
	s.nodeBearerAdmissionClient = newNodeBearerAdmissionClient(cfg.NodeWriterConnectTo)
	s.nodeBearerAdmissionSlots = make(chan struct{}, nodeBearerAdmissionSlotCount)
	s.nodePeerPinnedClients = map[nodePeerRoute]*http.Client{}
	s.initNodeMembership()
	for _, route := range s.nodePeers {
		if route.ConnectTo != "" && s.nodePeerPinnedClients[route] == nil {
			s.nodePeerPinnedClients[route] = newPinnedNodePeerClient(cfg.DefaultTimeout+10*time.Second, route)
		}
	}
	s.cloudOSRegistry.Register(&cloudos.Computer{
		ID:           "node-100",
		Name:         "node-100",
		OS:           "linux",
		Capabilities: []string{"status"},
		Status:       "online",
	})
	if cfg.ConfigDir != "" || cfg.SecretStoreDir != "" || cfg.SecretStoreKeyFile != "" || cfg.SecretIngressStateFile != "" {
		if cfg.SecretStoreDir == "" {
			cfg.SecretStoreDir = filepath.Join(cfg.ConfigDir, "secrets")
		}
		if cfg.SecretStoreKeyFile == "" {
			cfg.SecretStoreKeyFile = filepath.Join(cfg.ConfigDir, "secret-store.key")
		}
		if cfg.SecretIngressStateFile == "" {
			cfg.SecretIngressStateFile = filepath.Join(cfg.SecretStoreDir, "requests.json")
		}
		if cfg.SecretIngressTTL <= 0 {
			cfg.SecretIngressTTL = 15 * time.Minute
		}
		s.cfg = cfg
		secretStore, secretStoreErr := NewSecretStoreWithStateFile(cfg.ConfigDir, cfg.SecretStoreDir, cfg.SecretStoreKeyFile, cfg.SecretIngressStateFile, cfg.Now)
		s.secretStore = secretStore
		if secretStore != nil {
			secretStore.commitAuthority = func(value any) error {
				return s.commitQuorumAuthorityState("secret_ingress", "current", value)
			}
		}
		s.secretStoreErr = secretStoreErr
		if secretStoreErr != nil {
			log.Printf("secret ingress store unavailable: %v", secretStoreErr)
		} else if err := s.loadTypedSecrets(); err != nil {
			s.typedSecrets.unreadable = err
			log.Printf("SECURITY passwords typed in the browser before this start are not masked in output: %v", err)
		}
	}
	s.cond = sync.NewCond(&s.mu)
	networkProxyStatePath := cfg.NetworkProxyStateFile
	if networkProxyStatePath == "" && cfg.ConfigDir != "" {
		networkProxyStatePath = filepath.Join(cfg.ConfigDir, "network_proxy_state.json")
	}
	networkProxy, err := NewNetworkProxyController(networkProxyStatePath, cfg.Now, nil)
	if err != nil {
		log.Printf("network proxy state load failed path=%s err=%v", networkProxyStatePath, err)
		networkProxy = newUnavailableNetworkProxyController(cfg.Now, err)
	}
	s.networkProxy = networkProxy
	if cfg.NetworkProxyRelayKeyFile != "" {
		key, keyErr := os.ReadFile(cfg.NetworkProxyRelayKeyFile)
		key = []byte(strings.TrimRight(string(key), " \t\r\n"))
		if keyErr != nil {
			log.Printf("network proxy relay key load failed path=%s err=%v", cfg.NetworkProxyRelayKeyFile, keyErr)
		} else if len(key) < 32 {
			log.Printf("network proxy relay key rejected path=%s: key must contain at least 32 bytes", cfg.NetworkProxyRelayKeyFile)
		} else {
			networkProxy.SetRelayKey(key)
			if cfg.NetworkProxyRelayURL != "" && cfg.RelayAgentToken != "" {
				s.networkProxyOffers = newNetworkProxyOfferBroker(key, cfg.NetworkProxyRelayURL)
			}
			if cfg.NetworkProxyRelayRevokeURL != "" {
				relayKey := append([]byte(nil), key...)
				relayURL := cfg.NetworkProxyRelayRevokeURL
				networkProxy.SetOnRevoke(func(capabilityID string) {
					go s.sendNetworkProxyRelayRevoke(relayURL, relayKey, capabilityID)
				})
			}
		}
	}
	s.instructionSet = newInstructionSet(cfg)
	if err := s.loadInstructionSetsState(); err != nil {
		log.Printf("instruction sets state load failed path=%s err=%v", s.instructionSetsStatePath(), err)
	}
	if err := s.loadVirtualMCPState(); err != nil {
		log.Printf("virtual MCP state load failed path=%s err=%v", s.virtualMCPStatePath(), err)
	}
	if err := s.loadRegistryState(); err != nil {
		log.Printf("registry state load failed path=%s err=%v", s.registryStatePath(), err)
	}
	if s.settingsRevision == 0 {
		s.recordSettingsRevisionLocked("system", "bootstrap", map[string]any{})
		if err := s.saveRegistryStateLocked(); err != nil {
			log.Printf("registry baseline revision save failed: %v", err)
		}
	}
	// The quorum startup path selects the durable format before opening a
	// local task store. A control bootstrap never invokes task restoration.
	if cfg.QuorumConfigFile == "" && s.sequenceAdmissionBindings == nil {
		if err := s.loadTaskState(); err != nil {
			if errors.Is(err, errSequenceProvision) {
				s.sequenceStartupErr = err
				return s
			}
			log.Printf("task state load failed path=%s err=%v", s.taskStatePath(), err)
		}
	}
	if err := s.loadManagedMCPState(); err != nil {
		log.Printf("MCP token state load failed path=%s err=%v", s.managedMCPStatePath(), err)
	}
	if !s.authContinuityEnabled() {
		if err := s.reconcileExistingMCPBearers(); err != nil {
			log.Printf("configured MCP bearer migration state failed path=%s err=%v", s.managedMCPStatePath(), err)
		}
	}
	if err := s.loadOAuthClientsState(); err != nil {
		log.Printf("OAuth client state load failed path=%s err=%v", s.oauthClientsStatePath(), err)
	}
	if err := s.loadAccessProfilesState(); err != nil {
		log.Printf("access profile state load failed path=%s err=%v", s.accessProfilesStatePath(), err)
	}
	if err := s.loadWebhookState(); err != nil {
		log.Printf("webhook state load failed path=%s err=%v", s.webhookStatePath(), err)
	}
	s.failover = s.loadFailoverConfig()
	home := os.Getenv("GPTADMIN_HOME")
	if home == "" {
		userHome, _ := os.UserHomeDir()
		home = userHome + "/.gptadmin"
	}
	s.updateStatePath = home + "/update_state.json"
	s.updateLockPath = home + "/update.lock"
	s.updateLauncher = DefaultUpdateLauncher()
	s.exposures.srv = s
	return s
}

func (s *Server) sendNetworkProxyRelayRevoke(relayURL string, key []byte, capabilityID string) {
	ticket, err := signNetworkProxyRevocation(key, capabilityID, time.Now().UTC().Add(30*time.Second))
	if err != nil {
		log.Printf("network proxy relay revoke ticket failed capability=%s err=%v", capabilityID, err)
		return
	}
	body, err := json.Marshal(map[string]string{"ticket": ticket})
	if err != nil {
		return
	}
	request, err := http.NewRequest(http.MethodPost, relayURL+"/v1/control/revoke", bytes.NewReader(body))
	if err != nil {
		log.Printf("network proxy relay revoke request failed capability=%s err=%v", capabilityID, err)
		return
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		log.Printf("network proxy relay revoke delivery failed capability=%s err=%v", capabilityID, err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		log.Printf("network proxy relay revoke rejected capability=%s status=%d", capabilityID, response.StatusCode)
	}
}

func (s *Server) managedMCPStatePath() string {
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.authStoreDir(), "mcp_tokens_state.json")
}

func configuredMCPBearerID(name string) string {
	return "configured-mcp-" + strings.ToLower(strings.ReplaceAll(name, "_", "-"))
}

func configuredMCPBearerDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func (s *Server) reconcileExistingMCPBearers() error {
	if len(s.cfg.ExistingMCPBearers) == 0 {
		return nil
	}
	now := s.now()
	changed := false
	s.mu.Lock()
	for name, token := range s.cfg.ExistingMCPBearers {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		id := configuredMCPBearerID(name)
		digest := configuredMCPBearerDigest(token)
		record, exists := s.managedMCP[id]
		if exists && record.TokenKind == configuredMCPBearerTokenKind && record.TokenDigest == digest {
			continue
		}
		s.managedMCP[id] = managedMCPToken{
			ID:          id,
			Role:        record.Role,
			ProfileID:   record.ProfileID,
			ClientID:    name,
			TokenDigest: digest,
			TokenKind:   configuredMCPBearerTokenKind,
			Status:      "migration",
			Scope:       "gptadmin.read gptadmin.exec",
			AccessMode:  accessModeFull,
			IssuedAt:    now.Unix(),
			CreatedAt:   now.Unix(),
			ExpiresAt:   now.AddDate(5, 0, 0).Unix(),
		}
		changed = true
	}
	if !changed {
		s.mu.Unlock()
		return nil
	}
	err := s.saveManagedMCPStateLocked()
	s.mu.Unlock()
	return err
}

func (s *Server) existingMCPBearerClaims(token string) (map[string]any, bool) {
	claims, ok, _ := s.existingMCPBearerClaimsChecked(token)
	return claims, ok
}

func (s *Server) existingMCPBearerClaimsChecked(token string) (map[string]any, bool, error) {
	digest := configuredMCPBearerDigest(token)
	now := s.now().Unix()
	lifecycle := s.effectiveBearerSecurityProfile().EnforceTokenLifecycle
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refreshManagedMCPStateLocked(); err != nil {
		return nil, false, err
	}
	// A configured copy of an existing durable key is not another principal.
	// Let the original verifier retain its identity, policy and lifecycle;
	// revoked/expired durable records must never fall back to the alias.
	for _, record := range s.managedMCP {
		if record.TokenKind == "durable" && record.TokenDigest != "" && hmac.Equal([]byte(record.TokenDigest), []byte(digest)) {
			return nil, false, nil
		}
	}
	for _, record := range s.managedMCP {
		if record.TokenKind != configuredMCPBearerTokenKind || record.RevokedAt != 0 || (lifecycle && record.ExpiresAt > 0 && record.ExpiresAt <= now) {
			continue
		}
		if hmac.Equal([]byte(record.TokenDigest), []byte(digest)) {
			return map[string]any{
				"sub":         "configured-mcp-bearer",
				"scope":       record.Scope,
				"access_mode": record.AccessMode,
				"client_id":   record.ClientID,
				"jti":         record.ID,
			}, true, nil
		}
	}
	return nil, false, nil
}

func (s *Server) registryStatePath() string {
	if s.cfg.RegistryStateFile != "" {
		return s.cfg.RegistryStateFile
	}
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.ConfigDir, "registry_state.json")
}

func (s *Server) loadRegistryState() error {
	path := s.registryStatePath()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var state persistentRegistryState
	if err := json.Unmarshal(b, &state); err != nil {
		return err
	}
	for key, value := range state.Settings.Values {
		if _, err := validateHubSettingValue(key, value); err == nil {
			s.settings.Values[key] = value
		}
	}
	s.settingsRevision = state.SettingsRevision
	s.settingsHistory = append([]settingsRevision(nil), state.SettingsHistory...)
	if state.AgentPolicies != nil {
		s.agentPolicies = state.AgentPolicies
	}
	s.tombstones = append([]agentTombstone(nil), state.Tombstones...)
	loaded := 0
	for id, digest := range state.RelayCredentials {
		if id != "" && digest != "" {
			s.relayCredentials[id] = digest
		}
	}
	for id, enrollment := range state.RelayEnrollments {
		if id != "" && enrollment.AgentID == id && enrollment.PublicKey != "" && enrollment.Challenge != "" {
			s.relayEnrollments[id] = enrollment
		}
	}
	for id, agent := range state.Agents {
		policy := s.agentPolicies[id]
		retentionDays := s.hubSettingIntLocked("stale_mcp_retention_days")
		if policy.RetentionDays > 0 {
			retentionDays = policy.RetentionDays
		}
		agentCutoff := s.now().Add(-time.Duration(retentionDays) * 24 * time.Hour).Unix()
		if agent.Kind != "virtual_shell" && !policy.Protected && !policy.NeverDelete && agent.LastSeen > 0 && agent.LastSeen < float64(agentCutoff) {
			delete(s.relayCredentials, id)
			delete(s.relayEnrollments, id)
			continue
		}
		if id == "" {
			id = agent.AgentID
		}
		if id == "" || id == "hub" {
			continue
		}
		agent.AgentID = id
		if agent.RegisteredAt <= 0 {
			agent.RegisteredAt = agent.LastSeen
		}
		if agent.FirstSeen <= 0 {
			agent.FirstSeen = agent.LastSeen
		}
		if agent.Status == "" || agent.Status == "online" || agent.Status == "running" || agent.Status == "offline" || agent.Status == "stale" {
			agent.Status = s.agentLifecycleStatusLocked(agent.LastSeen)
			switch agent.Status {
			case "online":
				agent.OfflineSince = 0
				agent.StaleSince = 0
			case "offline":
				if agent.OfflineSince <= 0 {
					agent.OfflineSince = agent.LastSeen + float64(s.hubSettingIntLocked("mcp_offline_after_seconds"))
				}
			case "stale":
				if agent.OfflineSince <= 0 {
					agent.OfflineSince = agent.LastSeen + float64(s.hubSettingIntLocked("mcp_offline_after_seconds"))
				}
				if agent.StaleSince <= 0 {
					agent.StaleSince = agent.LastSeen + float64(s.hubSettingIntLocked("mcp_stale_after_seconds"))
				}
			}
		}
		if agent.Meta == nil {
			agent.Meta = map[string]any{}
		}
		agent.Meta["restored_from_state"] = true
		agent.Meta["state_file"] = path
		cp := agent
		s.agents[id] = &cp
		loaded++
	}
	for id, token := range state.LocalExecutorTokens {
		if id == "" || token == "" {
			continue
		}
		if _, ok := s.agents[id]; !ok {
			continue
		}
		if s.localExecutorTokens == nil {
			s.localExecutorTokens = map[string]string{}
		}
		s.localExecutorTokens[id] = token
	}
	if loaded > 0 {
		log.Printf("registry state loaded path=%s agents=%d saved_at=%.0f", path, loaded, state.SavedAt)
	}
	return nil
}

func (s *Server) saveRegistryStateLocked() error { return s.saveRegistryLocked(false) }

// saveObservedRegistryLocked saves what this node heard from its executors.
func (s *Server) saveObservedRegistryLocked() error { return s.saveRegistryLocked(true) }

func (s *Server) saveRegistryLocked(observed bool) error {
	path := s.registryStatePath()
	if path == "" {
		return nil
	}
	state := persistentRegistryState{
		SavedAt:             nowFloat(),
		BuildVersion:        BuildVersion,
		GitCommit:           GitCommit,
		Agents:              map[string]Agent{},
		RelayCredentials:    map[string]string{},
		RelayEnrollments:    map[string]relayEnrollment{},
		LocalExecutorTokens: map[string]string{},
		Settings:            s.settings,
		SettingsRevision:    s.settingsRevision,
		SettingsHistory:     append([]settingsRevision(nil), s.settingsHistory...),
		AgentPolicies:       map[string]agentCleanupPolicy{},
		Tombstones:          append([]agentTombstone(nil), s.tombstones...),
	}
	for id, agent := range s.agents {
		if id == "" || agent == nil || id == "hub" {
			continue
		}
		cp := *agent
		cp.Meta = cloneMap(cp.Meta)
		delete(cp.Meta, "public_mcp_endpoint")
		delete(cp.Meta, "public_mcp_path")
		delete(cp.Meta, "public_mcp_slug")
		delete(cp.Meta, "public_mcp_auth")
		delete(cp.Meta, "exposed_by_default")
		delete(cp.Meta, "restored_from_state")
		delete(cp.Meta, "state_file")
		state.Agents[id] = cp
	}
	for id, digest := range s.relayCredentials {
		if id != "" && digest != "" {
			state.RelayCredentials[id] = digest
		}
	}
	for id, enrollment := range s.relayEnrollments {
		if id != "" && enrollment.AgentID == id {
			state.RelayEnrollments[id] = enrollment
		}
	}
	for id, policy := range s.agentPolicies {
		if id != "" {
			state.AgentPolicies[id] = policy
		}
	}
	// Self-enrolled agent credentials must survive a Hub restart: the agent
	// never learns a shared secret, this binding is the only way its poll
	// authenticates. Same-box local executors re-register on boot, so only
	// the self_enrolled bindings are persisted.
	for id, agent := range s.agents {
		if agent == nil || !truthyAny(agent.Meta["self_enrolled"]) {
			continue
		}
		if token := s.localExecutorTokens[id]; token != "" {
			state.LocalExecutorTokens[id] = token
		}
	}
	return withStateFileLock(path, func() error {
		if err := mergeRegistryAgentsFromDisk(path, &state); err != nil {
			return err
		}
		if s.ordered != nil {
			ordered, err := s.orderEnrollments(path, state, observed)
			if err != nil {
				return err
			}
			state = ordered
		}
		quorumState := state
		quorumState.LocalExecutorTokens = nil
		key := "current"
		if s.quorumControlOnly() {
			key = "enrollment"
			quorumState = registryEnrollments(state)
		}
		if err := s.commitQuorumAuthorityState("registry", key, quorumState); err != nil {
			return fmt.Errorf("commit quorum registry state: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return err
		}
		b, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return err
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
			return err
		}
		if err := os.Chmod(tmp, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	})
}

func (s *Server) prepareAgentLocked(agent *Agent) {
	if agent == nil {
		return
	}
	now := agent.LastSeen
	if now <= 0 {
		now = nowFloat()
		agent.LastSeen = now
	}
	if old := s.agents[agent.AgentID]; old != nil {
		agent.RegisteredAt = old.RegisteredAt
		agent.FirstSeen = old.FirstSeen
		if agent.RegisteredAt <= 0 {
			agent.RegisteredAt = old.LastSeen
		}
		if agent.FirstSeen <= 0 {
			agent.FirstSeen = old.LastSeen
		}
	} else {
		if agent.RegisteredAt <= 0 {
			agent.RegisteredAt = now
		}
		if agent.FirstSeen <= 0 {
			agent.FirstSeen = now
		}
	}
	if agent.Status == "online" || agent.Status == "awaiting_approval" {
		agent.OfflineSince = 0
		agent.StaleSince = 0
	}
}

func (s *Server) markAgentOnlineLocked(agent *Agent, now float64) {
	if agent == nil {
		return
	}
	if agent.RegisteredAt <= 0 {
		agent.RegisteredAt = now
	}
	if agent.FirstSeen <= 0 {
		agent.FirstSeen = now
	}
	agent.LastSeen = now
	agent.Status = "online"
	agent.OfflineSince = 0
	agent.StaleSince = 0
}

func (s *Server) agentLifecycleStatusLocked(lastSeen float64) string {
	if lastSeen <= 0 {
		return "stale"
	}
	age := s.now().Unix() - int64(lastSeen)
	if age >= int64(s.hubSettingIntLocked("mcp_stale_after_seconds")) {
		return "stale"
	}
	if age >= int64(s.hubSettingIntLocked("mcp_offline_after_seconds")) {
		return "offline"
	}
	return "online"
}

func (s *Server) refreshAgentLifecycleLocked() int {
	changed := 0
	for _, agent := range s.agents {
		if agent == nil || agent.AgentID == "hub" || agent.Kind == "virtual_mcp" || agent.Status == "awaiting_approval" || agent.Status == "failed" {
			continue
		}
		next := s.agentLifecycleStatusLocked(agent.LastSeen)
		if agent.Status != next {
			now := nowFloat()
			switch next {
			case "online":
				agent.OfflineSince = 0
				agent.StaleSince = 0
			case "offline":
				if agent.OfflineSince <= 0 {
					agent.OfflineSince = now
				}
				agent.StaleSince = 0
			case "stale":
				if agent.OfflineSince <= 0 {
					agent.OfflineSince = agent.LastSeen + float64(s.hubSettingIntLocked("mcp_offline_after_seconds"))
				}
				if agent.StaleSince <= 0 {
					agent.StaleSince = now
				}
			}
			agent.Status = next
			changed++
		}
	}
	return changed
}

func (s *Server) cleanupCandidatesLocked() []map[string]any {
	return s.registryCleanupCandidatesLocked(false)
}

func (s *Server) registryCleanupCandidatesLocked(includeShell bool) []map[string]any {
	globalDays := s.hubSettingIntLocked("stale_mcp_retention_days")
	items := []map[string]any{}
	for id, agent := range s.agents {
		if id == "" || id == "hub" || agent == nil || (!includeShell && agent.Kind == "virtual_shell") || agent.Status != "stale" || agent.LastSeen <= 0 {
			continue
		}
		policy := s.agentPolicies[id]
		days := globalDays
		if policy.RetentionDays > 0 {
			days = policy.RetentionDays
		}
		ageDays := int(s.now().Sub(time.Unix(int64(agent.LastSeen), 0)).Hours() / 24)
		eligible := ageDays >= days && !policy.Protected && !policy.NeverDelete
		reason := "retention_not_reached"
		switch {
		case policy.Protected:
			reason = "protected"
		case policy.NeverDelete:
			reason = "never_delete"
		case eligible:
			reason = "retention_expired"
		}
		if agent.Kind == "virtual_shell" {
			if blocked := s.shellCleanupBlockerLocked(id); blocked != "" {
				eligible, reason = false, blocked
			}
		}
		items = append(items, map[string]any{"agent_id": id, "name": agent.Name, "kind": agent.Kind, "status": agent.Status, "last_seen": agent.LastSeen, "age_days": ageDays, "retention_days": days, "eligible": eligible, "reason": reason, "policy": policy})
	}
	sort.Slice(items, func(i, j int) bool { return firstString(items[i], "agent_id") < firstString(items[j], "agent_id") })
	return items
}

func (s *Server) deleteStaleAgentLocked(id, reason string) bool {
	agent := s.agents[id]
	if agent == nil {
		return false
	}
	policy := s.agentPolicies[id]
	s.tombstones = append(s.tombstones, agentTombstone{AgentID: id, Name: agent.Name, Kind: agent.Kind, LastSeen: agent.LastSeen, DeletedAt: nowFloat(), DeleteReason: reason, Policy: policy})
	if len(s.tombstones) > 1000 {
		s.tombstones = s.tombstones[len(s.tombstones)-1000:]
	}
	delete(s.agents, id)
	delete(s.relayCredentials, id)
	delete(s.relayEnrollments, id)
	delete(s.relayQueues, id)
	delete(s.agentPolicies, id)
	delete(s.localExecutorTokens, id)
	delete(s.localExecutors, id)
	return true
}

func (s *Server) cleanupStaleMCPAgentsLocked() []string {
	if !s.hubSettingBoolLocked("mcp_auto_cleanup_enabled") {
		return []string{}
	}
	removed := []string{}
	for _, item := range s.cleanupCandidatesLocked() {
		if item["eligible"] == true {
			id := firstString(item, "agent_id")
			if s.deleteStaleAgentLocked(id, "retention_expired") {
				removed = append(removed, id)
			}
		}
	}
	sort.Strings(removed)
	return removed
}

func hubSettingDefinitionFor(key string) (hubSettingDefinition, bool) {
	for _, def := range hubSettingRegistry {
		if def.Key == key {
			return def, true
		}
	}
	return hubSettingDefinition{}, false
}

func validateHubSettingValue(key string, value any) (any, error) {
	def, ok := hubSettingDefinitionFor(key)
	if !ok {
		return nil, fmt.Errorf("unknown hub setting %q", key)
	}
	switch def.Type {
	case "object":
		if key == "preferred_slots" {
			return validateSlotSettings(value)
		}
		if key == connectionToolListsSetting {
			return validateConnectionToolLists(value)
		}
		if key == meshCommandRoutesKey {
			return validateMeshCommandRoutes(value)
		}
		bindings, ok := value.(map[string]any)
		if !ok || key != "public_app_bindings" || len(bindings) > 256 {
			return nil, fmt.Errorf("%s must be an object with at most 256 bindings", key)
		}
		clean := make(map[string]any, len(bindings))
		targets := make(map[string]bool, len(bindings))
		for slug, raw := range bindings {
			target, ok := raw.(string)
			if !ok || slug == "" || len(slug) > 128 || slug != agentSlug(slug) || len(target) > 512 || !strings.HasPrefix(target, "mcp:shell:") {
				return nil, fmt.Errorf("invalid public app binding")
			}
			parts := strings.SplitN(strings.TrimPrefix(target, "mcp:shell:"), ":", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.TrimSpace(target) != target || strings.ContainsAny(target, "/\\") {
				return nil, fmt.Errorf("invalid public app binding target")
			}
			if targets[target] {
				return nil, fmt.Errorf("a child may have only one public app binding")
			}
			targets[target] = true
			clean[slug] = target
		}
		return clean, nil
	case "boolean":
		v, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("%s must be boolean", key)
		}
		return v, nil
	case "integer":
		if key == "vault_outbox_max_events" || key == "shell_queue_long_poll_seconds" || key == "file_transfer_chunk_bytes" || key == "file_transfer_concurrency" || key == "file_transfer_expiry_seconds" || key == "exec_output_default_bytes" || key == "exec_output_max_bytes" || key == "job_output_default_bytes" || strings.HasPrefix(key, "content_") || strings.HasPrefix(key, "receipt_") {
			if _, ok := publicBindingExpectedRevision(value); !ok {
				return nil, fmt.Errorf("%s must be an integer", key)
			}
		}
		v := intFromAny(value)
		if def.Minimum != nil && v < *def.Minimum {
			return nil, fmt.Errorf("%s must be >= %d", key, *def.Minimum)
		}
		if def.Maximum != nil && v > *def.Maximum {
			return nil, fmt.Errorf("%s must be <= %d", key, *def.Maximum)
		}
		return v, nil
	case "string":
		v, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%s must be string", key)
		}
		if len(def.Options) > 0 && !containsString(def.Options, v) {
			return nil, fmt.Errorf("%s must be one of %s", key, strings.Join(def.Options, ", "))
		}
		return v, nil
	default:
		return nil, fmt.Errorf("unsupported hub setting type %q", def.Type)
	}
}

// Binding revisions must be integral JSON numbers; a truncated fraction or
// a loosely parsed string must never satisfy a compare-and-swap.
func publicBindingExpectedRevision(value any) (int64, bool) {
	switch n := value.(type) {
	case int:
		return int64(n), n >= 0
	case int64:
		return n, n >= 0
	case json.Number:
		v, err := n.Int64()
		return v, err == nil && v >= 0
	case float64:
		v := int64(n)
		return v, v >= 0 && float64(v) == n
	default:
		return 0, false
	}
}

func (s *Server) hubSettingIntLocked(key string) int {
	if value, ok := s.settings.Values[key]; ok {
		if v, err := validateHubSettingValue(key, value); err == nil {
			return v.(int)
		}
	}
	def, _ := hubSettingDefinitionFor(key)
	return intFromAny(def.Default)
}

func (s *Server) hubSettingBoolLocked(key string) bool {
	if value, ok := s.settings.Values[key]; ok {
		if v, err := validateHubSettingValue(key, value); err == nil {
			return v.(bool)
		}
	}
	def, _ := hubSettingDefinitionFor(key)
	v, _ := def.Default.(bool)
	return v
}

// hubSettingStringLocked returns a string setting. An unknown key or an
// invalid value falls back to the registered default, so a corrupted
// configuration never removes a published capability.
func (s *Server) hubSettingStringLocked(key string) string {
	if value, ok := s.settings.Values[key]; ok {
		if v, err := validateHubSettingValue(key, value); err == nil {
			return v.(string)
		}
	}
	def, _ := hubSettingDefinitionFor(key)
	v, _ := def.Default.(string)
	return v
}

func (s *Server) hubSettingsLocked() map[string]any {
	out := map[string]any{}
	for _, def := range hubSettingRegistry {
		if value, ok := s.settings.Values[def.Key]; ok {
			out[def.Key] = value
		} else {
			out[def.Key] = def.Default
		}
	}
	return out
}

func hubSettingsSchema() map[string]any {
	defs := make([]hubSettingDefinition, len(hubSettingRegistry))
	copy(defs, hubSettingRegistry)
	return map[string]any{"version": 1, "settings": defs}
}

func (s *Server) settingsRevisionValuesLocked() map[string]any {
	values := s.hubSettingsLocked()
	for _, def := range hubSettingRegistry {
		if def.Secret {
			delete(values, def.Key)
		}
	}
	return values
}

func (s *Server) recordSettingsRevisionLocked(actor, source string, changes map[string]any) settingsRevision {
	s.settingsRevision++
	rev := settingsRevision{Revision: s.settingsRevision, Time: s.now().Format(time.RFC3339), Actor: actor, Source: source, Changes: cloneMap(changes), Values: s.settingsRevisionValuesLocked()}
	s.settingsHistory = append(s.settingsHistory, rev)
	if len(s.settingsHistory) > 200 {
		s.settingsHistory = s.settingsHistory[len(s.settingsHistory)-200:]
	}
	return rev
}

func (s *Server) rollbackSettingsLocked(revision int64, actor, source string) (settingsRevision, error) {
	var target *settingsRevision
	for i := range s.settingsHistory {
		if s.settingsHistory[i].Revision == revision {
			cp := s.settingsHistory[i]
			target = &cp
			break
		}
	}
	if target == nil {
		return settingsRevision{}, fmt.Errorf("settings revision %d not found", revision)
	}
	previous := cloneMap(s.settings.Values)
	if _, known := target.Values[connectionToolListsSetting]; !known {
		// An older revision had no per-connection lists.
		delete(s.settings.Values, connectionToolListsSetting)
	}
	for key, value := range target.Values {
		if _, err := validateHubSettingValue(key, value); err == nil {
			s.settings.Values[key] = value
		}
	}
	changes := map[string]any{}
	for key, newv := range s.settings.Values {
		if fmt.Sprint(previous[key]) != fmt.Sprint(newv) {
			changes[key] = map[string]any{"old": previous[key], "new": newv}
		}
	}
	return s.recordSettingsRevisionLocked(actor, source, changes), nil
}

func (s *Server) applyHubSettingsLocked(updates map[string]any) (map[string]any, error) {
	if len(updates) == 0 {
		return nil, fmt.Errorf("no settings supplied")
	}
	changed := map[string]any{}
	previous := cloneMap(s.settings.Values)
	validated := make(map[string]any, len(updates))
	for key, raw := range updates {
		value, err := validateHubSettingValue(key, raw)
		if err != nil {
			return nil, err
		}
		validated[key] = value
	}
	for key, value := range validated {
		if old, ok := s.settings.Values[key]; !ok || fmt.Sprint(old) != fmt.Sprint(value) {
			changed[key] = map[string]any{"old": old, "new": value}
			s.settings.Values[key] = value
		}
	}
	if s.hubSettingIntLocked("mcp_stale_after_seconds") < s.hubSettingIntLocked("mcp_offline_after_seconds") {
		s.settings.Values = previous
		return nil, fmt.Errorf("mcp_stale_after_seconds must be >= mcp_offline_after_seconds")
	}
	if s.hubSettingIntLocked("shell_outbox_backoff_cap_seconds") < s.hubSettingIntLocked("shell_outbox_backoff_base_seconds") {
		s.settings.Values = previous
		return nil, fmt.Errorf("shell_outbox_backoff_cap_seconds must be >= shell_outbox_backoff_base_seconds")
	}
	if s.hubSettingIntLocked("exec_output_default_bytes") > s.hubSettingIntLocked("exec_output_max_bytes") {
		s.settings.Values = previous
		return nil, fmt.Errorf("exec_output_default_bytes must be <= exec_output_max_bytes")
	}
	if s.hubSettingIntLocked("content_source_max_bytes") > s.hubSettingIntLocked("content_total_max_bytes") {
		s.settings.Values = previous
		return nil, fmt.Errorf("content_source_max_bytes must be <= content_total_max_bytes")
	}
	if s.hubSettingIntLocked("receipt_spill_preview_bytes") > s.hubSettingIntLocked("receipt_string_max_bytes") || s.hubSettingIntLocked("receipt_string_max_bytes") > s.hubSettingIntLocked("receipt_result_max_bytes") {
		s.settings.Values = previous
		return nil, fmt.Errorf("receipt spill preview must be <= string maximum <= result maximum")
	}
	return changed, nil
}

func (s *Server) registryCleanupLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	lastCleanup := time.Time{}
	leaseClosed := false
	for {
		// Observe overlapping signed renewals even when no queue request arrives.
		if !leaseClosed && s.requireSequenceQueue() != nil {
			leaseClosed = true
			log.Print("sequence queue authorization closed; fresh admission required")
		}
		if s.quorumNode != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := s.ensureQuorumAuthorityMaterialized(ctx)
			cancel()
			if err != nil {
				select {
				case <-ticker.C:
					continue
				case <-s.taskRuntimeStop:
					return
				}
			}
		}
		s.mu.Lock()
		changed := s.refreshAgentLifecycleLocked()
		expiredJobs, taskErr := s.maintainTaskStateLocked()
		if !leaseClosed && taskErr == nil {
			s.resumeOriginalSendersLocked()
		}
		if taskErr != nil {
			log.Printf("task maintenance commit failed: %v", taskErr)
		}
		removed := []string{}
		if lastCleanup.IsZero() || s.now().Sub(lastCleanup) >= time.Hour {
			removed = s.cleanupStaleMCPAgentsLocked()
			lastCleanup = s.now()
		}
		if len(removed) > 0 {
			s.addAuditLocked("stale_mcp_auto_cleanup", map[string]any{"removed": removed, "retention_days": s.hubSettingIntLocked("stale_mcp_retention_days")})
		}
		if len(expiredJobs) > 0 {
			s.addAuditLocked("orphan_shell_jobs_expired", map[string]any{"job_ids": expiredJobs, "count": len(expiredJobs)})
		}
		if changed > 0 || len(removed) > 0 {
			if err := s.saveObservedRegistryLocked(); err != nil {
				log.Printf("registry lifecycle save failed: %v", err)
			}
		}
		s.mu.Unlock()
		select {
		case <-ticker.C:
		case <-s.taskRuntimeStop:
			return
		}
	}
}

func (s *Server) ListenAndServe() error {
	if err := s.requireSequenceQueue(); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		_ = s.Close()
		return err
	}
	return s.ServeContext(context.Background(), listener)
}

// ServeContext lets the combined node own one listener and one shutdown signal.
func (s *Server) ServeContext(ctx context.Context, listener net.Listener) error {
	return s.ServeWithExecutor(ctx, listener, nil)
}

// ServeWithExecutor keeps the embedded queue available until admitted HTTP
// calls finish, then stops the executor before closing the task store.
func (s *Server) ServeWithExecutor(ctx context.Context, listener net.Listener, start func(http.Handler) func()) error {
	return s.ServeWithReader(ctx, listener, start, nil)
}

// ServeWithReader binds an optional Reader transport to this Server's exact handler.
func (s *Server) ServeWithReader(ctx context.Context, listener net.Listener, start func(http.Handler) func(), reader func(http.Handler) (func(), error)) error {
	defer s.Close()
	defer listener.Close()
	if err := s.checkSequenceLocalExecutor(); err != nil {
		return err
	}
	if s.cfg.PollMaxTimeout < 0 {
		return fmt.Errorf("MCP_RELAY_POLL_MAX_TIMEOUT must be an integer from 5 to 120 seconds")
	}
	if err := s.InitializeAuthContinuity(); err != nil {
		return err
	}
	if err := s.requireSequenceQueue(); err != nil {
		return err
	}
	if err := s.startOrdered(ctx); err != nil {
		return err
	}
	if err := s.openQuorum(); err != nil {
		return err
	}
	// Local worker state belongs to this node. Opening, seeding and restoring
	// the control quorum never invoke this local task runtime operation.
	// Provisioned queues also wait for the authority runtime lock and the
	// verified local registration before ordinary (non-Raft) recovery.
	if s.quorumControlOnly() || (s.cfg.QuorumConfigFile == "" && s.sequenceAdmissionBindings != nil) {
		s.mu.Lock()
		err := s.loadTaskState()
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	if s.nodePeersErr != nil {
		return s.nodePeersErr
	}
	if s.fleetTransferAllowlistErr != nil {
		return s.fleetTransferAllowlistErr
	}
	if s.secretStoreErr != nil {
		return fmt.Errorf("secret ingress store unavailable: %w", s.secretStoreErr)
	}
	if err := os.MkdirAll(s.cfg.OutputDir, 0o750); err != nil {
		log.Printf("output dir unavailable: %v", err)
	}
	log.Printf("gptadmin go hub listening addr=%s config_dir=%s public_dir=%s", s.cfg.Addr, s.cfg.ConfigDir, s.cfg.PublicDir)
	if s.receiptCopyGeneration() != "" {
		if err := s.initReceiptCopies(); err != nil {
			return err
		}
		copyCtx, cancelCopies := context.WithCancel(ctx)
		contentStopped := make(chan struct{})
		go func() { defer close(contentStopped); s.catchUpContentCopies(copyCtx) }()
		defer func() { cancelCopies(); <-contentStopped }()
	}
	go s.registryCleanupLoop()
	s.loadConnectionRights()
	s.startMembershipLoops()
	defer s.stopMembershipLoops()
	s.stopSubscriptions = ctx.Done()
	handler := s.Handler()
	if reader != nil {
		stop, err := reader(handler)
		if err != nil {
			return err
		}
		defer stop()
	}
	listener, public := s.withOriginTLS(listener, handler)
	srv := &http.Server{Addr: s.cfg.Addr, Handler: public, ReadHeaderTimeout: 10 * time.Second}
	s.setNodeHandoffHTTPServer(srv)
	defer srv.Close()
	done := make(chan error, 2)
	var privateSrv *http.Server
	if s.quorumPrivateTLS != nil {
		privateListener, err := s.quorumPrivateTLS.listen()
		if err != nil {
			return fmt.Errorf("private quorum HTTPS listener: %w", err)
		}
		defer privateListener.Close()
		privateSrv = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		defer privateSrv.Close()
		go func() { done <- privateSrv.Serve(privateListener) }()
	}
	meshSrv := s.serveMeshPeers(handler)
	defer meshSrv.Close()
	go func() { done <- srv.Serve(listener) }()
	if start != nil {
		stop := start(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), embeddedQueueKey{}, true)))
		}))
		defer stop()
	}
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		// Idle executors can reconnect immediately. Do not hold the listener
		// handoff open for their entire long-poll timeout.
		s.mu.Lock()
		s.stoppingPolls = true
		s.cond.Broadcast()
		s.mu.Unlock()
		grace := s.cfg.ShutdownGrace
		if grace <= 0 {
			grace = 10 * time.Second
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := meshSrv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		if privateSrv != nil {
			if err := privateSrv.Shutdown(shutdownCtx); err != nil {
				return err
			}
		}
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.ordered != nil {
		mux.HandleFunc(orderedSyncPath, s.orderedSync)
	}
	mux.HandleFunc("/admin/api/auth-snapshot/", s.authSnapshotHTTP)
	mux.HandleFunc("/admin/api/nodes", s.nodeMembershipHTTP)
	mux.HandleFunc("/admin/api/nodes/", s.nodeMembershipHTTP)
	mux.HandleFunc(memberQueuePrefix, s.memberExecutorQueue)
	mux.HandleFunc(meshCommandsPath, s.requireCtl(s.meshCommandsHTTP))
	mux.HandleFunc("/admin/api/node/drain", s.requireCtl(s.nodeDrainHTTP))
	mux.HandleFunc(plannedCapabilityPath, s.plannedCapabilityHTTP)
	mux.HandleFunc("/admin/api/node/handoff", s.requireCtl(s.nodeHandoffHTTP))
	mux.HandleFunc("/admin/api/agents/connect-info", s.requireCtl(s.trackAccessOperation(s.adminAgentConnectInfo)))
	mux.HandleFunc("/version", s.version)
	mux.HandleFunc("/livez", s.livez)
	mux.HandleFunc("/healthz", s.healthz)
	mux.HandleFunc("/metrics", s.hubMetrics)
	cloudos.RegisterRoutes(mux, s.cloudOSRegistry, s.cloudOSTunnel)
	mux.HandleFunc("/api/v1/cloud-os/shell/computers", s.cloudOSShellComputers)
	mux.HandleFunc("/api/v1/cloud-os/shell/exec", s.cloudOSShellExec)
	mux.HandleFunc("/api/v1/cloud-os/shell/inspect", s.cloudOSShellInspect)
	mux.HandleFunc("/api/v1/cloud-os/shell/read", s.cloudOSShellRead)
	mux.HandleFunc("/api/v1/cloud-os/shell/write", s.cloudOSShellWrite)
	mux.HandleFunc("/api/v1/cloud-os/browser/connectors", s.cloudOSBrowserConnectors)
	mux.HandleFunc("/api/v1/cloud-os/browser/tabs", s.cloudOSBrowserTabs)
	mux.HandleFunc("/api/v1/cloud-os/browser/navigate", s.cloudOSBrowserNavigate)
	mux.HandleFunc("/api/v1/cloud-os/browser/screenshot", s.cloudOSBrowserScreenshot)
	mux.HandleFunc("/api/v1/cloud-os/browser/snapshot", s.cloudOSBrowserSnapshot)
	mux.HandleFunc("/api/v1/cloud-os/browser/pages", s.cloudOSBrowserTabs)
	mux.HandleFunc("/api/v1/cloud-os/browser/click", s.cloudOSBrowserClick)
	mux.HandleFunc("/actions/openapi.yaml", s.actionsOpenAPI)
	mux.HandleFunc("/actions/instructions.md", s.actionsInstructions)
	mux.HandleFunc("/artifacts/shellmcp.json", s.requireArtifact(s.shellmcpArtifactManifest))
	mux.HandleFunc("/artifacts/shellmcp.tar.gz", s.requireArtifact(s.shellmcpArtifactDownload))
	mux.HandleFunc("/artifacts/shellmcp-android-arm64.json", s.requireArtifact(s.androidShellmcpArtifactManifest))
	mux.HandleFunc("/artifacts/shellmcp-android-arm64.bin", s.requireArtifact(s.androidShellmcpArtifactDownload))
	// Legacy rootd artifact aliases: old services still point ROOTD_UPDATE_MANIFEST_URL here.
	mux.HandleFunc("/artifacts/rootd.json", s.requireArtifact(s.shellmcpArtifactManifest))
	mux.HandleFunc("/artifacts/rootd.tar.gz", s.requireArtifact(s.shellmcpArtifactDownload))
	mux.HandleFunc("/heartbeat", s.requireShell(s.heartbeat))
	mux.HandleFunc("/servers", s.requireCtl(s.serversList))
	mux.HandleFunc("/bulk/exec", s.requireCtl(s.bulkExec))
	mux.HandleFunc("/queue/", s.requireShell(s.queue))
	mux.HandleFunc("/tasks/", s.requireCtl(s.tasksEndpoint))
	mux.HandleFunc("/mcp-relay/register", s.mcpRelayRegister)
	mux.HandleFunc("/mcp-relay/poll/", s.mcpRelayPoll)
	mux.HandleFunc("/mcp-relay/result/", s.mcpRelayResult)
	mux.HandleFunc("/mcp-relay/servers", s.requireCtl(s.mcpRelayServers))
	mux.HandleFunc("/mcp-relay/grepmesh", s.requireCtl(s.mcpRelayGrepMeshTopology))
	mux.HandleFunc("/mcp-relay/list_mcp_servers", s.requireCtl(s.mcpRelayServers))
	// Legacy aliases kept for old clients only. Do not expose in OpenAPI.
	mux.HandleFunc("/mcp-relay/agents", s.requireCtl(s.mcpRelayAgents))
	mux.HandleFunc("/mcp-relay/list_mcp_agents", s.requireCtl(s.mcpRelayAgents))
	mux.HandleFunc("/mcp-relay/list_mcp_tools", s.requireCtl(s.mcpRelayTools))
	mux.HandleFunc("/mcp-relay/tools", s.requireCtl(s.mcpRelayTools))
	mux.HandleFunc("/mcp-relay/expand", s.requireCtl(s.mcpRelayExpand))
	mux.HandleFunc("/mcp-relay/call_mcp_tool", s.requireCtl(s.mcpRelayCall))
	mux.HandleFunc("/mcp-relay/call", s.requireCtl(s.mcpRelayCall))
	mux.HandleFunc("/mcp-relay/shell_exec", s.requireCtl(s.mcpRelayShellExec))
	mux.HandleFunc("/mcp-relay/get_mcp_job/", s.requireCtl(s.mcpRelayJob))
	mux.HandleFunc("/mcp-relay/job/", s.requireCtl(s.mcpRelayJob))
	mux.HandleFunc("/webhooks/v1/", s.webhookEndpoint)
	mux.HandleFunc("/webhook-jobs/", s.webhookJobEndpoint)
	mux.HandleFunc("/webhook-routes", s.requireCtl(s.webhookRoutesEndpoint))
	mux.HandleFunc("/webhook-routes/", s.requireCtl(s.webhookRoutesEndpoint))
	mux.HandleFunc("/admin/api/webhook-jobs", s.requireCtl(s.adminWebhookJobEndpoint))
	mux.HandleFunc("/admin/api/webhook-jobs/", s.requireCtl(s.adminWebhookJobEndpoint))
	mux.HandleFunc(oauthResourceMetadataPath, s.oauthProtectedResource)
	mux.HandleFunc(oauthServerMetadataPath, s.oauthAuthorizationServer)
	mux.HandleFunc("/register", s.oauthRegister)
	mux.HandleFunc("/admin/api/oauth/recover-registration", s.requireCtl(s.adminRecoverOAuthRegistration))
	mux.HandleFunc("/admin/api/oauth/registration-status", s.requireCtl(s.adminOAuthRegistrationStatus))
	mux.HandleFunc("/authorize", s.oauthAuthorize)
	mux.HandleFunc("/token", s.oauthToken)
	// Canonical OAuth paths are namespaced; root aliases remain for clients
	// pinned to the pre-contract endpoint names during the migration window.
	mux.HandleFunc("/oauth/authorize", s.oauthAuthorize)
	mux.HandleFunc(childOAuthCallbackPrefix, s.childOAuthCallback)
	mux.HandleFunc("/oauth/token", s.oauthToken)
	mux.HandleFunc("/mcp", s.mcpEndpoint)
	mux.HandleFunc(ownerReadPath, s.ownerReadHTTP)
	mux.HandleFunc("/connect", s.connectionPage)
	mux.HandleFunc("/connect.json", s.connectionPage)
	mux.HandleFunc("/connect/callback", s.browserOAuthCallback)
	mux.HandleFunc("/secret-input/", s.secretIngress)
	mux.HandleFunc(fileSharePath, s.httpFileShare)
	mux.HandleFunc(fileShareAttachPath, s.acceptFileShareStream)
	mux.HandleFunc("/_services/", s.httpServiceEndpoint)
	mux.HandleFunc(browserGrepMeshPrefix, s.browserGrepMeshEndpoint)
	mux.HandleFunc("/server/", s.serverMCPEndpoint)
	// Legacy alias kept for old pinned MCP URLs.
	mux.HandleFunc("/agent/", s.agentMCPEndpoint)
	mux.HandleFunc("/connection/", s.connectionMCPEndpoint)
	mux.HandleFunc("/mcp-prompt/prompt", s.mcpPrompt)
	mux.HandleFunc("/mcp-prompt/call", s.mcpPromptCall)
	mux.HandleFunc("/proxy-control/v1/request", s.requireCtl(s.networkProxyRequestHTTP))
	mux.HandleFunc("/proxy-control/v1/approve", s.requireCtl(s.networkProxyApproveHTTP))
	mux.HandleFunc("/proxy-control/v1/issue", s.requireCtl(s.networkProxyIssueHTTP))
	mux.HandleFunc("/proxy-control/v1/open", s.requireCtl(s.networkProxyOpenHTTP))
	mux.HandleFunc("/proxy-control/v1/status", s.requireCtl(s.networkProxyStatusHTTP))
	mux.HandleFunc("/proxy-control/v1/revoke", s.requireCtl(s.networkProxyRevokeHTTP))
	mux.HandleFunc("/proxy-agent/offers", s.networkProxyOfferPullHTTP)
	mux.HandleFunc("/proxy-agent/public-key", s.networkProxyOfferPublicKeyHTTP)
	mux.HandleFunc("/admin/api/proxy-route", s.requireCtl(s.adminProxyRoute))
	mux.HandleFunc("/admin/api/proxy-route/", s.requireCtl(s.adminProxyRoute))
	mux.HandleFunc("/admin/api/mcp/manage", s.requireCtl(s.handleAdminMCPManage))
	mux.HandleFunc("/admin/api/settings", s.requireCtl(s.adminSettings))
	mux.HandleFunc("/admin/api/settings/history", s.requireCtl(s.adminSettingsHistory))
	mux.HandleFunc("/admin/api/settings/rollback", s.requireCtl(s.adminSettingsRollback))
	mux.HandleFunc("/admin/api/registry-maintenance", s.requireCtl(s.adminRegistryMaintenance))
	mux.HandleFunc("/admin/api/diagnose", s.requireCtl(s.adminDiagnose))
	mux.HandleFunc("/admin/api/handover", s.requireCtl(s.adminHandover))
	mux.HandleFunc("/admin/api/virtual-mcps", s.requireCtl(s.adminVirtualMCPEndpoint))
	mux.HandleFunc("/admin/api/virtual-mcps/", s.requireCtl(s.adminVirtualMCPEndpoint))
	mux.HandleFunc("/bootstrap/", bootstrapNoStore(s.externalBootstrap))
	mux.HandleFunc("/admin/api/bootstrap-links", bootstrapNoStore(s.requireCtl(s.adminBootstrapLinks)))
	mux.HandleFunc("/admin/api/bootstrap-links/", bootstrapNoStore(s.requireCtl(s.adminBootstrapLinks)))
	mux.HandleFunc("/admin/api/mcp/issue-token", s.requireCtl(s.trackAccessOperation(s.adminMCPIssueToken)))
	mux.HandleFunc("/admin/api/mcp/tokens/", s.requireCtl(s.trackAccessOperation(s.adminMCPTokenAction)))
	mux.HandleFunc("/admin/api/access-profiles", s.requireCtl(s.adminAccessProfiles))
	mux.HandleFunc("/admin/api/access-profiles/", s.requireCtl(s.trackAccessOperation(s.adminAccessProfile)))
	mux.HandleFunc("/admin/api/access-profile-trees/", s.requireCtl(s.trackAccessOperation(s.adminAccessProfileTree)))
	mux.HandleFunc("/admin/api/client-bindings/", s.requireCtl(s.trackAccessOperation(s.adminClientBinding)))
	mux.HandleFunc("/admin/api/client-tools/", s.requireCtl(s.trackAccessOperation(s.adminClientTool)))
	mux.HandleFunc("/admin/api/client-access/", s.requireCtl(s.adminClientAccess))
	mux.HandleFunc("/admin/api/mcp/resources/list", s.requireCtl(s.adminMCPResourcesList))
	mux.HandleFunc("/admin/api/mcp/resources/read", s.requireCtl(s.adminMCPResourceRead))
	mux.HandleFunc("/admin/api/auth/rotate-oauth", s.requireCtl(s.adminRotateOAuth))
	mux.HandleFunc("/admin/api/security/env", s.requireCtl(s.adminSecurityEnv))
	mux.HandleFunc("/admin/api/security/reauth", s.requireCtl(s.adminSecurityReauth))
	mux.HandleFunc("/admin/api/security/heartbeat", s.requireCtl(s.adminSecurityHeartbeat))
	mux.HandleFunc("/admin/api/security/preset", s.requireCtl(s.adminSecurityPreset))
	mux.HandleFunc("/admin/api/security/profile", s.requireCtl(s.adminSecurityProfile))
	mux.HandleFunc("/admin/api/security/mfa/totp/enroll", s.requireCtl(s.adminTOTPEnroll))
	mux.HandleFunc("/admin/api/security/mfa/totp/verify", s.requireCtl(s.adminTOTPVerify))
	mux.HandleFunc("/admin/api/security/mfa/webauthn/register/begin", s.requireCtl(s.adminWebAuthnRegisterBegin))
	mux.HandleFunc("/admin/api/security/mfa/webauthn/register/finish", s.requireCtl(s.adminWebAuthnRegisterFinish))
	// Login ceremonies are the one admin surface reachable before the admin
	// session exists. The handler still requires an exact same-origin browser
	// request (or an existing internal credential), so it cannot become a
	// cross-site credential oracle.
	mux.HandleFunc("/admin/api/security/mfa/webauthn/login/begin", s.requireWebAuthnBrowser(s.adminWebAuthnLoginBegin))
	mux.HandleFunc("/admin/api/security/mfa/webauthn/login/finish", s.requireWebAuthnBrowser(s.adminWebAuthnLoginFinish))
	mux.HandleFunc("/admin/api/telemetry", s.requireCtl(s.adminTelemetry))
	mux.HandleFunc("/admin/api/telemetry/event", s.requireCtl(s.adminTelemetry))
	mux.HandleFunc("/admin/api/clients/revoke-all", s.requireCtl(s.adminClientsRevokeAll))
	mux.HandleFunc("/admin/api/clients/", s.requireCtl(s.adminClientDeleteDispatch))
	mux.HandleFunc("/admin/api/overview", s.requireCtl(s.adminOverview))
	mux.HandleFunc("/admin/api/secrets", s.adminSecrets)
	mux.HandleFunc("/admin/api/machines", s.requireCtl(s.adminMachines))
	mux.HandleFunc("/admin/api/machine-display", s.requireCtl(s.adminMachineDisplay))
	mux.HandleFunc("/admin/api/servers/resources", s.requireCtl(s.adminServerResources))
	mux.HandleFunc("/admin/api/instruction-sets/default", s.requireCtl(s.adminDefaultInstructionSet))
	mux.HandleFunc("/admin/api/instruction-sets", s.requireCtl(s.adminInstructionSets))
	mux.HandleFunc("/admin/api/instruction-sets/", s.requireCtl(s.adminInstructionSet))
	mux.HandleFunc("/admin/api/update", s.requireCtl(s.adminTriggerUpdate))
	mux.HandleFunc("/admin/api/failover/state", s.requireCtl(s.adminFailoverState))
	mux.HandleFunc("/admin/api/failover/reclaim/accept", s.requireCtl(s.adminFailoverReclaimAccept))
	mux.HandleFunc("/admin/api/failover/reclaim", s.requireCtl(s.adminFailoverReclaim))
	mux.HandleFunc("/admin/api/failover", s.requireCtl(s.adminFailover))
	mux.HandleFunc("/admin/api/jobs", s.requireCtl(s.adminJobs))
	mux.HandleFunc("/admin/api/tasks/", s.requireCtl(s.adminTaskReceipt))
	mux.HandleFunc("/admin/api/mcp/tool", s.requireCtl(s.adminMCPTool))
	mux.HandleFunc("/admin/api/calls", s.requireCtl(s.adminCalls))
	mux.HandleFunc("/admin/api/audit", s.requireCtl(s.adminAudit))
	mux.HandleFunc("/admin/api/console", s.requireCtl(s.adminConsole))
	mux.HandleFunc("/admin/api/operations", s.requireCtl(s.adminOperations))
	mux.HandleFunc("/admin/api/connection-debug", s.requireCtl(s.connectionDebug))
	mux.HandleFunc("/admin/api/approvals", s.requireCtl(s.adminApprovals))
	if s.cfg.ApprovalInbox {
		mux.HandleFunc("GET /admin/inbox/{$}", func(w http.ResponseWriter, r *http.Request) {
			if s.cfg.AdminPassword != "" && !s.adminSessionValid(r) {
				http.Redirect(w, r, "/admin/login?next=%2Fadmin%2Finbox%2F", http.StatusFound)
				return
			}
			s.requireCtl(s.adminInbox)(w, r)
		})
		mux.HandleFunc("/admin/inbox/", s.requireCtl(s.adminInbox))
	}
	mux.HandleFunc("/admin/api/approvals/", s.requireCtl(s.adminApproval))
	mux.HandleFunc("/admin/api/client-roles/", s.requireCtl(s.trackAccessOperation(s.adminClientRole)))
	mux.HandleFunc("/admin/api/clients", s.requireCtl(s.adminClients))
	mux.HandleFunc("/admin/api/direct-mcp/pair-confirmation", s.requireCtl(s.adminPairConfirmation))
	mux.HandleFunc("/admin/api/plugins/grepmesh-browser", s.adminBrowserGrepMeshEnrollment)
	mux.HandleFunc("/admin/login", s.adminLogin)
	mux.HandleFunc("/admin/logout", s.adminLogout)
	mux.HandleFunc(exposeAuthPath, s.exposeAuthHTTP)
	mux.HandleFunc("/cloudos", s.cloudOSUI)
	mux.HandleFunc("/cloudos/", s.cloudOSUI)
	// The hub's own entry point is the lightweight, password-gated admin UI.
	// CloudOS is an optional static payload at /cloudos/; the exact-root
	// pattern keeps every other unmatched path on its normal 404 route.
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/admin/legacy/", s.adminLegacyStatic)
	mux.HandleFunc("/admin/", s.adminStatic)
	mux.HandleFunc("/admin", s.adminIndex)
	var operationalErrors *operationalErrorStore
	if s.cfg.ConfigDir != "" {
		segment, valid := operationalSegmentBytes(strings.TrimSpace(os.Getenv("GPTADMIN_OPERATIONAL_ERROR_SEGMENT_BYTES")))
		if !valid {
			log.Print("invalid GPTADMIN_OPERATIONAL_ERROR_SEGMENT_BYTES; using the documented default")
		}
		operationalErrors = &operationalErrorStore{dir: filepath.Join(s.cfg.ConfigDir, "operational-errors"), segmentBytes: segment, now: s.now}
	}
	handler := withRequestTrace(withIngressAudit(withCORS(s.withCloudOSAuth(s.withOwnerReceiptRouting(s.withQuorumAdmission(s.authSnapshotGate(mux))))), operationalErrors))
	return s.withLocalIngressReadiness(s.withExposeIngress(s.trackAnswers(handler)))
}

// cloudOSUI serves the locally installed CloudOS UI (cloudos-ui build output
// below PublicDir) on the same Hub origin. Personal FRP hostnames already
// route to this Hub, so this does not create a second public hostname or
// authentication ceremony, and no separate UI service is required.
// The desktop is the gateway to the user's files, so its entry documents and
// assets require the same admin password session as the /api/v1/cloud-os/
// API; anonymous browsers are sent to the login and returned afterwards.
func (s *Server) cloudOSUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/cloudos" {
		http.Redirect(w, r, "/cloudos/", http.StatusTemporaryRedirect)
		return
	}
	if s.cfg.AdminPassword != "" && !s.adminSessionValid(r) {
		http.Redirect(w, r, "/admin/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	root := filepath.Join(s.cfg.PublicDir, "cloudos-ui")
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "CloudOS UI is not installed"})
		return
	}
	// The entry document must always revalidate: asset names are
	// content-hashed, so a stale cached index.html referencing chunks that a
	// rebuild removed leaves the desktop on a blank screen.
	if name := strings.TrimPrefix(r.URL.Path, "/cloudos/"); name == "" || name == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, filepath.Join(root, "index.html"))
		return
	}
	http.StripPrefix("/cloudos/", http.FileServer(http.Dir(root))).ServeHTTP(w, r)
}

func (s *Server) httpServiceEndpoint(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/_services/")
	parts := strings.SplitN(trimmed, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		http.NotFound(w, r)
		return
	}
	serviceSlug, endpointName := parts[0], parts[1]
	var endpoint map[string]any
	s.mu.Lock()
	for _, a := range s.agents {
		if agentSlug(a.AgentID) != serviceSlug && agentSlug(a.Name) != serviceSlug {
			continue
		}
		for _, raw := range sliceValue(a.Meta["http_endpoints"]) {
			ep := mapValue(raw)
			if firstString(ep, "name") == endpointName {
				endpoint = ep
				break
			}
		}
		break
	}
	s.mu.Unlock()
	if endpoint == nil {
		http.NotFound(w, r)
		return
	}
	// Only endpoints that explicitly opt in as a public capability are exposed
	// through the tunnel. This prevents a private MCP that happens to register an
	// http_endpoints entry from accidentally becoming publicly reachable.
	if !isPublicCapability(endpoint) {
		http.NotFound(w, r)
		return
	}
	targetRaw := firstString(endpoint, "local_url")
	target, err := url.Parse(targetRaw)
	if err != nil || target.Scheme != "http" || !isLoopbackServiceHost(target.Hostname()) || target.Port() == "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{"detail": "invalid service endpoint"})
		return
	}
	prefix := "/_services/" + serviceSlug + "/" + endpointName
	proxy := httputil.NewSingleHostReverseProxy(target)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		if truthyAny(endpoint["strip_prefix"]) {
			rest := strings.TrimPrefix(req.URL.Path, prefix)
			if rest == "" {
				rest = "/"
			}
			req.URL.Path = rest
		}
		req.Header.Set("X-Forwarded-Prefix", prefix)
		req.Header.Set("X-Forwarded-Proto", requestScheme(r))
		req.Header.Set("X-Forwarded-Host", r.Host)
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		log.Printf("http service proxy failed agent=%s endpoint=%s target=%s err=%v", serviceSlug, endpointName, targetRaw, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"detail": "service unavailable"})
	}
	proxy.ServeHTTP(w, r)
}

func isLoopbackServiceHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// isPublicCapability reports whether an http_endpoints entry has explicitly
// opted in to being reachable through the public tunnel ingress.
func isPublicCapability(endpoint map[string]any) bool {
	return strings.TrimSpace(strings.ToLower(firstString(endpoint, "visibility"))) == "public-capability"
}

func truthyAny(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return truthyString(x)
	default:
		return false
	}
}

func sliceValue(v any) []any {
	if xs, ok := v.([]any); ok {
		return xs
	}
	return nil
}

func requestScheme(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); v != "" {
		return v
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// withCloudOSAuth is the single chokepoint for the whole CloudOS desktop
// API: shell execution, file read/write, process and network control are
// never served unauthenticated. Bearer callers reuse the /mcp auth classes;
// browsers reuse the admin password session.
func (s *Server) withCloudOSAuth(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/cloud-os/") {
			if !s.cloudOSAuthOk(w, r) {
				return
			}
			if r.Header.Get("Authorization") == "" && s.cfg.AdminPassword != "" && s.adminSessionValid(r) {
				r = nonAgentWorkflow(r)
			} else if r.Method != http.MethodGet && r.Method != http.MethodHead {
				r = requestWithInstructionContext(r, nil)
				if failure := s.requireInstructionContext(r, "cloudos", r.URL.Path); failure != nil {
					writeJSON(w, http.StatusPreconditionRequired, failure)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	}
}

func (s *Server) cloudOSAuthOk(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return s.mcpAuth(w, r)
	}
	if s.cfg.AdminPassword != "" && s.adminSessionValid(r) {
		s.authAudit("cloudos_auth_ok", r, map[string]any{"auth_kind": "admin_cookie"})
		return true
	}
	s.authAudit("cloudos_auth_denied", r, map[string]any{"reason": "no bearer or admin session"})
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.oauthResourceMetadataURL(r)+`", scope="gptadmin.read gptadmin.exec"`)
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized",
		"detail": "CloudOS requires login", "admin_login": s.origin(r) + "/admin/login"})
	return false
}

func withCORS(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "authorization,content-type,if-match,x-ctl-token,x-mcp-relay-token")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	capabilities := []string{quorumControlCapability}
	if envDirectoryLock {
		capabilities = append(capabilities, "env-directory-lock-v1")
	}
	info := map[string]any{"ok": true, "name": "gptadmin-go-hub", "build_version": BuildVersion, "git_commit": GitCommit, "capabilities": capabilities}
	if s.quorumNode != nil {
		info["quorum_mode"] = s.quorumMode
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) livez(w http.ResponseWriter, r *http.Request) {
	// Liveness answers whether this process can serve HTTP. It intentionally
	// does not encode quorum leadership or write readiness: followers are live
	// replicas and must not look dead to process supervisors. Use /healthz
	// when a caller needs leader/write readiness.
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "live": true, "name": "gptadmin-go-hub",
		"build_version": BuildVersion, "git_commit": GitCommit,
	})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if s.ordered != nil {
		// The ordered identity is the mesh NodeId on every node: the
		// coordinator's own id and the writer id the other nodes report are
		// one value, so ingress and update admission compare one space.
		nodeID := s.ordered.id
		if nodeID == "" {
			nodeID = s.orderedNodeID()
		}
		orderedHealth := s.ordered.healthContext(r.Context())
		writerID, _ := orderedHealth["coordinator"].(string)
		if writerID == "" && s.cfg.AuthSourceID != "" {
			// An enrolled reader may start before mesh-node has published its
			// local owner view. The authenticated control source is still the
			// authoritative writer identity for health and ingress routing.
			writerID = s.cfg.AuthSourceID
		}
		role := "reader"
		// A legacy-auth node has no auth continuity to promote: it writes
		// locally whenever the mesh does not fence it.
		if orderedHealth["writable"] == true && (!s.authContinuityEnabled() || s.authModeForOwner(writerID) == "writer") {
			role = "writer"
			writerID = nodeID
		}
		var legacy struct {
			ClusterID string `json:"cluster_id"`
		}
		if raw, err := os.ReadFile(s.cfg.LegacyQuorumConfigFile); err == nil {
			_ = json.Unmarshal(raw, &legacy)
		}
		response := map[string]any{"ok": true, "mesh_mode": "ordered", "node_id": nodeID, "role": role, "writer_id": writerID, "cluster_id": legacy.ClusterID, "ordered": orderedHealth}
		response["local_executor_gate_supported"] = true
		// Task persistence can hold mu across disk I/O. This diagnostic is immutable.
		if dangling := s.danglingAccessProfiles.Load(); dangling != nil && len(*dangling) > 0 {
			response["access_profiles_dangling"] = *dangling
		}
		if rights := s.connectionRightsHealth(); rights != nil {
			response["connection_rights"] = rights
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	if s.quorumNode != nil {
		status := s.quorumNode.Status()
		if err := s.quorumNode.VerifyLeader(r.Context()); err != nil {
			replicaReady := s.taskQuorumReplicaReady() == nil
			baselineReady := s.taskQuorumBaselineReady()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok": false, "hub_ready": false, "role": "follower", "leader_id": status.LeaderID,
				"node_id": status.NodeID, "cluster_id": status.ClusterID, "quorum_mode": s.quorumMode,
				"voter_count": status.VoterCount, "replica_ready": replicaReady, "baseline_ready": baselineReady,
				"applied_index": s.quorumNode.ExternalAppliedIndex(), "raft_applied_index": status.AppliedIndex,
			})
			return
		}
		if err := s.ensureQuorumAuthorityMaterialized(r.Context()); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok": false, "hub_ready": false, "role": "leader", "detail": "quorum authority state is not ready",
				"node_id": status.NodeID, "cluster_id": status.ClusterID, "quorum_mode": s.quorumMode,
				"voter_count": status.VoterCount, "replica_ready": false, "baseline_ready": s.taskQuorumBaselineReady(),
				"applied_index": s.quorumNode.ExternalAppliedIndex(), "raft_applied_index": status.AppliedIndex,
			})
			return
		}
		if err := s.taskQuorumReady(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok": false, "hub_ready": false, "role": "leader", "detail": "quorum Hub state is not ready",
				"node_id": status.NodeID, "cluster_id": status.ClusterID, "quorum_mode": s.quorumMode,
				"voter_count": status.VoterCount, "replica_ready": s.taskQuorumReplicaReady() == nil, "baseline_ready": s.taskQuorumBaselineReady(),
				"applied_index": s.quorumNode.ExternalAppliedIndex(), "raft_applied_index": status.AppliedIndex,
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "hub_ready": true, "role": "leader", "leader_id": status.NodeID,
			"node_id": status.NodeID, "cluster_id": status.ClusterID, "quorum_mode": s.quorumMode,
			"voter_count": status.VoterCount, "replica_ready": true,
			"applied_index": s.quorumNode.ExternalAppliedIndex(), "raft_applied_index": status.AppliedIndex,
		})
		return
	}
	response := map[string]any{"ok": true}
	if rights := s.connectionRightsHealth(); rights != nil {
		response["connection_rights"] = rights
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) requireCtl(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/api/instruction-sets/default" && (r.Method == http.MethodGet || r.Method == http.MethodPut) {
			w.Header().Set("Cache-Control", "no-store")
		}
		if strings.HasPrefix(r.URL.Path, "/admin/api/instruction-sets/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if strings.HasPrefix(r.URL.Path, "/admin/api/access-profiles/") || strings.HasPrefix(r.URL.Path, "/admin/api/client-bindings/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken) {
			s.markLegacyCtlToken(w)
			if !s.legacyCtlTokenAllowed() {
				s.authAudit("ctl_auth_denied", r, map[string]any{"reason": "legacy ctl token migration deadline passed"})
				s.writeCtlUnauthorized(w, r)
				return
			}
			s.authAudit("ctl_auth_ok", r, map[string]any{"auth_kind": "ctl_token"})
			next(w, r)
			return
		}
		// An unset admin password means the dashboard has no cookie gate; it must
		// not turn every request into an authenticated relay API request.
		if s.cfg.AdminPassword != "" && s.adminSessionValid(r) {
			s.authAudit("ctl_auth_ok", r, map[string]any{"auth_kind": "admin_cookie"})
			next(w, r)
			return
		}
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			claims, configured, stateErr := s.existingMCPBearerClaimsChecked(strings.TrimSpace(auth[7:]))
			if s.replyAccessStateUnavailable(w, r, stateErr) {
				return
			}
			if configured {
				s.authAudit("ctl_auth_ok", r, map[string]any{"auth_kind": configuredMCPBearerTokenKind, "client_id": claims["client_id"]})
				*r = *requestWithAuthClaims(r, claims)
				if !s.bindAuthenticatedAccessProfile(w, r, claims) {
					return
				}
				if !s.clientHTTPPathAllowed(r) {
					writeJSON(w, http.StatusForbidden, map[string]any{"detail": "MCP client credentials cannot access the admin API"})
					return
				}
				next(w, r)
				return
			}
		}
		if claims, err := s.verifyBearerJWTFromRequest(r); err == nil {
			s.authAudit("ctl_auth_ok", r, map[string]any{"auth_kind": "oauth_jwt", "jwt_claims": claims})
			*r = *requestWithAuthClaims(r, claims)
			if !s.bindAuthenticatedAccessProfile(w, r, claims) {
				return
			}
			if !s.clientHTTPPathAllowed(r) {
				detail := "MCP client credentials cannot access the admin API"
				if requestAccessMode(r) == accessModeReadonly {
					detail = "read-only client cannot access the admin API"
				}
				writeJSON(w, http.StatusForbidden, map[string]any{"detail": detail})
				return
			}
			next(w, r)
			return
		} else {
			s.authAudit("ctl_auth_denied", r, nodeBearerAuthDeniedAuditFields(err))
			if s.replyAccessStateUnavailable(w, r, err) {
				return
			}
			if nodeBearerUnavailable(err) {
				writeNodeBearerUnavailable(w, err)
				return
			}
		}
		if s.authFailureRateLimited(w, r) {
			return
		}
		s.writeCtlUnauthorized(w, r)
	}
}

func (s *Server) requireWebAuthnBrowser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken) {
			next(w, r)
			return
		}
		if s.cfg.AdminPassword != "" && s.adminSessionValid(r) {
			next(w, r)
			return
		}
		expected := strings.TrimRight(s.origin(r), "/")
		requestOrigin := strings.TrimRight(strings.TrimSpace(r.Header.Get("Origin")), "/")
		if requestOrigin == "" {
			if referer, err := url.Parse(r.Referer()); err == nil && referer.Scheme != "" && referer.Host != "" {
				requestOrigin = strings.TrimRight(referer.Scheme+"://"+referer.Host, "/")
			}
		}
		if requestOrigin != expected {
			s.authAudit("webauthn_browser_denied", r, map[string]any{"reason": "same-origin required"})
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "same-origin browser request required"})
			return
		}
		next(w, r)
	}
}

func (s *Server) requireRelay(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.RelayAgentToken != "" && (tokenMatches(r, s.cfg.RelayAgentToken) || hmac.Equal([]byte(r.Header.Get("X-MCP-Relay-Token")), []byte(s.cfg.RelayAgentToken))) {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
	return false
}

func relayCredential(r *http.Request) string {
	if authorization := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authorization), "bearer ") {
		return strings.TrimSpace(authorization[len("Bearer "):])
	}
	return strings.TrimSpace(r.Header.Get("X-MCP-Relay-Token"))
}

func relayCredentialDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

// relayEnrollmentAllowed deliberately accepts the administrator password only
// for POST /mcp-relay/register. Poll and result calls must use an agent-bound
// credential, so knowledge of the password never grants ongoing relay access.
func (s *Server) relayEnrollmentAllowed(credential string) bool {
	return credential != "" && s.cfg.AdminPassword != "" && hmac.Equal([]byte(credential), []byte(s.cfg.AdminPassword))
}

func (s *Server) legacyRelayCredentialAllowed(credential string) bool {
	return credential != "" && s.cfg.RelayAgentToken != "" && hmac.Equal([]byte(credential), []byte(s.cfg.RelayAgentToken))
}

func (s *Server) relayCredentialAllowedLocked(agentID, credential string) bool {
	digest := s.relayCredentials[agentID]
	return credential != "" && digest != "" && hmac.Equal([]byte(relayCredentialDigest(credential)), []byte(digest))
}

func newRelayCredential() (string, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	return "gptr_" + base64.RawURLEncoding.EncodeToString(secret), nil
}

func relayEnrollmentMessage(agentID, challenge string) []byte {
	return []byte("gptadmin-relay-enroll-v1\n" + agentID + "\n" + challenge)
}

func verifyRelayEnrollment(agentID string, enrollment relayEnrollment, signatureB64 string) bool {
	publicDER, err := base64.RawURLEncoding.DecodeString(enrollment.PublicKey)
	if err != nil {
		return false
	}
	parsed, err := x509.ParsePKIXPublicKey(publicDER)
	if err != nil {
		return false
	}
	publicKey, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return false
	}
	signature, err := base64.RawURLEncoding.DecodeString(signatureB64)
	return err == nil && ed25519.Verify(publicKey, relayEnrollmentMessage(agentID, enrollment.Challenge), signature)
}

func relayFingerprintMatches(publicKey, fingerprint string) bool {
	publicDER, err := base64.RawURLEncoding.DecodeString(publicKey)
	if err != nil {
		return false
	}
	digest := sha256.Sum256(publicDER)
	return hmac.Equal([]byte(strings.ToLower(fingerprint)), []byte(hex.EncodeToString(digest[:])))
}

func (s *Server) requireArtifact(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// ShellMCP updates use the agent-bound credential, so they remain
		// possible after the human CLI bearer migration deadline.
		if s.cfg.ShellToken != "" && tokenMatches(r, s.cfg.ShellToken) && (s.cfg.ShellToken != s.cfg.CtlToken || s.legacyCtlTokenAllowed()) {
			next(w, r)
			return
		}
		s.requireCtl(next)(w, r)
	}
}

func (s *Server) requireShell(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		expected := s.cfg.ShellToken
		credentialClass := durableProbeNoCredential
		if expected != "" {
			credentialClass = durableProbeSharedCredential
		}
		quorumExecutor := s.authenticatedQuorumExecutor(r)
		if quorumExecutor {
			r = r.WithContext(context.WithValue(r.Context(), attestedVoterKey{}, r.Header.Get(quorumExecutorHeader)))
		}
		r.Header.Del(selfEnrollTokenHeader)
		r.Header.Del(globalShellAuthHeader)
		s.mu.Lock()
		if strings.HasPrefix(r.URL.Path, "/queue/") {
			rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/queue/"), "/")
			parts := strings.Split(rest, "/")
			name, _ := url.PathUnescape(parts[0])
			name = canonicalShellQueueName(name)
			target := "shell:" + name
			if r.Method == http.MethodGet && len(parts) == 1 && parts[0] == name && s.handleShellExecutorRebindLocked(w, r, target) {
				s.mu.Unlock()
				return
			}
			if s.remoteMemberExecutorLocked(target) {
				// A member poll comes through its enrolled queue or an attested voter.
				credentialClass = durableProbeMemberCredential
				expected = ""
			} else if local := s.localExecutorTokens[target]; local != "" {
				credentialClass = durableProbeLocalCredential
				expected = local
			} else if a := s.agents["shell:"+name]; a != nil && firstString(a.Meta, shellTokenHashMetaKey) != "" {
				// Raft replicates the credential hash, never the raw local binding.
				credentialClass = durableProbeBoundCredential
				expected = ""
				if s.pendingShellEnrollmentAllowedLocked(name, r) {
					expected = bearerToken(r)
				}
			} else if expected == "" || !tokenMatches(r, expected) {
				// Self-enrollment: a bare queue poll for an agent the Hub has
				// never seen may register its own fresh credential. The agent
				// then sits in the pending list until an admin approves it;
				// known agents keep strict shared-or-bound token auth.
				enrollmentProbe := len(parts) == 1 || len(parts) == 2 && parts[1] == "durable-capability" && parts[0] == name
				if enroll := s.queueSelfEnrollToken(r, "shell:"+name, enrollmentProbe); enroll != "" {
					expected = enroll
					r.Header.Set(selfEnrollTokenHeader, enroll)
				}
			} else if expected != "" && expected == s.cfg.ShellToken {
				// Authenticated with the Hub's own shell credential. On a
				// standalone install this marks the agent installed alongside
				// this Hub as trusted (see StandaloneAutoTrust).
				r.Header.Set(globalShellAuthHeader, "1")
			}
		}
		allowed := quorumExecutor || expected != "" && tokenMatches(r, expected)
		if r.URL.Path == "/heartbeat" {
			for _, local := range s.localExecutorTokens {
				allowed = allowed || tokenMatches(r, local)
			}
		}
		s.mu.Unlock()
		if !allowed && r.URL.Path == "/heartbeat" {
			if target, err := quorumExecutorTarget(r); err == nil && target != "" {
				s.mu.Lock()
				allowed = s.pendingShellEnrollmentAllowedLocked(strings.TrimPrefix(target, "shell:"), r)
				s.mu.Unlock()
			}
		}
		if !allowed {
			s.durableProbeDiagnostic.denied(r, durableProbeRequireShell, credentialClass, http.StatusUnauthorized)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func tokenMatches(r *http.Request, expected string) bool {
	candidates := []string{
		r.Header.Get("X-CTL-Token"),
		r.Header.Get("X-GPTAdmin-Token"),
		r.Header.Get("X-MCP-Relay-Token"),
		r.URL.Query().Get("token"),
	}
	if h := strings.TrimSpace(r.Header.Get("Authorization")); h != "" {
		if strings.HasPrefix(strings.ToLower(h), "bearer ") {
			candidates = append(candidates, strings.TrimSpace(h[7:]))
		} else {
			candidates = append(candidates, h)
		}
	}
	for _, got := range candidates {
		if got == expected {
			return true
		}
	}
	return false
}

const selfEnrollTokenHeader = "X-GPTAdmin-Self-Enroll-Token"

const globalShellAuthHeader = "X-GPTAdmin-Global-Shell-Auth"

// maxSelfEnrollPendingAgents bounds registry growth from unapproved
// self-enrollment attempts; admins clean the pending list by approving or
// letting stale cleanup remove rejected candidates.
const maxSelfEnrollPendingAgents = 100

const shellTokenHashMetaKey = "shell_token_hash"

func shellEnrollmentToken(r *http.Request) string {
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(strings.ToLower(authorization), "bearer ") {
		return ""
	}
	credential := strings.TrimSpace(authorization[len("Bearer "):])
	if len(credential) < 16 || len(credential) > 4096 || strings.ContainsAny(credential, " \t\r\n<>") {
		return ""
	}
	return credential
}

func shellTokenHash(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

// pendingShellEnrollmentAllowedLocked accepts an unknown ShellMCP credential
// only for its own pending record: an existing agent matches the credential
// hash pinned during its first self-enrolled poll. A raw credential is never
// persisted or exposed through this path.
func (s *Server) pendingShellEnrollmentAllowedLocked(name string, r *http.Request) bool {
	if name == "" || canonicalShellQueueName(name) != name || strings.ContainsAny(name, "/\\") {
		return false
	}
	credential := shellEnrollmentToken(r)
	if credential == "" {
		return false
	}
	agent := s.agents["shell:"+name]
	if agent == nil {
		return false
	}
	pinned, _ := agent.Meta[shellTokenHashMetaKey].(string)
	return pinned != "" && hmac.Equal([]byte(pinned), []byte(shellTokenHash(credential)))
}

func bearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" {
		return strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return h
}

// queueSelfEnrollToken validates a bare GET /queue/<name> poll from an agent
// the Hub has never seen as a self-enrollment attempt and returns the bearer
// credential to bind to the new agent. It returns "" when the attempt must
// keep the normal 401 path. The caller holds s.mu; the auth-failure window
// uses its own mutex, so this stays lock-order safe.
func (s *Server) queueSelfEnrollToken(r *http.Request, agentID string, barePoll bool) string {
	if !barePoll || r.Method != http.MethodGet {
		return ""
	}
	if s.agents[agentID] != nil || s.localExecutorTokens[agentID] != "" {
		return ""
	}
	token := bearerToken(r)
	if len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n<>") {
		return ""
	}
	pending := 0
	for _, agent := range s.agents {
		if agent != nil && agent.Status == "awaiting_approval" {
			pending++
		}
	}
	if pending >= maxSelfEnrollPendingAgents {
		return ""
	}
	if !s.allowAuthFailure(r) {
		return ""
	}
	return token
}

// The public Actions document contains the installed schema and request origin.
// It reads neither replicated policy nor client credentials.
func publicActionsSchemaRead(r *http.Request) bool {
	return r.URL.Path == "/actions/openapi.yaml" && (r.Method == http.MethodGet || r.Method == http.MethodHead)
}

func (s *Server) actionsOpenAPI(w http.ResponseWriter, r *http.Request) {
	body := defaultCustomGPTActionsOpenAPI(s.actionsSpecOrigin(r))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// actionsInstructions serves the ready-to-paste Custom GPT instructions text
// from the public payload so the admin UI and operators always copy the
// current prompt instead of a stale local file.
func (s *Server) actionsInstructions(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(s.cfg.PublicDir, "custom-gpt-instructions.md")
	w.Header().Set("Cache-Control", "no-store")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		http.ServeContent(w, r, "custom-gpt-instructions.md", time.Time{}, strings.NewReader(embeddedCustomGPTInstructions))
		return
	} else if err != nil {
		status := http.StatusInternalServerError
		if os.IsPermission(err) {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]any{"detail": "Custom GPT instructions file is unavailable"})
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	http.ServeFile(w, r, path)
}

// actionsSpecOrigin advertises the public host the Actions spec was actually
// fetched from. OpenAI Custom GPTs require servers.url to share the domain of
// the OpenAPI URL, and this hub is published under several public hosts (the
// main domain and per-user tenant hosts), so the configured PublicOrigin would
// mislabel every spec fetched through any other host.
func (s *Server) actionsSpecOrigin(r *http.Request) string {
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	if host == "" || isLoopbackServiceHost(stripPort(host)) {
		return s.origin(r)
	}
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		scheme = "http"
	}
	return normalizePublicURL(scheme + "://" + host)
}

func stripPort(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return hostport
}

// legacyActionsOpenAPIContract is retained only for source compatibility while
// callers migrate to the Custom-GPT-safe default contract above. It is not
// registered as an HTTP handler.
func (s *Server) legacyActionsOpenAPIContract(w http.ResponseWriter, r *http.Request) {
	origin := s.origin(r)
	yaml := fmt.Sprintf(`openapi: 3.1.0
info:
  title: Bez Hands MCP Relay
  version: "1.0.0"
  description: |
    Compact control API: discover → schema → execute. Poll job when background=true.

    Shell hosts and MCP services are exposed as Bez Hands servers with ids like shell:<server_name>.
    The hub itself is exposed as target "hub" for registry and approval tools.
servers:
  - url: %s
security:
  - bearerAuth: []
paths:
  /mcp-relay/servers:
    get:
      operationId: discover
      summary: Discover targets
      description: List compact MCP targets. Add detail=full only when metadata is needed.
      parameters:
        - name: detail
          in: query
          required: false
          description: Opt in to transport, capabilities and metadata.
          schema:
            type: string
            enum: [full]
      responses:
        "200":
          description: Available MCP servers
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/DiscoverResponse"
  /mcp-relay/expand:
    post:
      operationId: expand
      summary: Read saved operation details without reexecuting
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [id]
              properties:
                id: {type: string}
                path: {type: string, description: JSON Pointer}
                offset: {type: integer, minimum: 0}
                limit: {type: integer, minimum: 1, maximum: 16000}
              additionalProperties: false
      responses:
        "200": {description: Saved data or UTF-8 page; expires after 30 minutes or eviction/restart}
  /mcp-relay/tools:
    post:
      operationId: schema
      summary: Get target schema
      description: List tools for one target from discover. Never use target="default".
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: "#/components/schemas/SchemaRequest"
      responses:
        "200":
          description: Tool list response or background job reference
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/Result"
  /mcp-relay/call:
    post:
      operationId: execute
      summary: Execute one tool
      description: Execute one tool on one selected target. Use schema first.
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: "#/components/schemas/ExecuteRequest"
      responses:
        "200":
          description: Tool call response or background job reference
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/Result"
        "428":
          description: A write-capable call is waiting for one administrator approval.
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/ApprovalRequired"
        "429":
          description: The bounded-autonomous profile has exhausted its write budget for the current window.
  /mcp-relay/job/{job_id}:
    get:
      operationId: job
      summary: Get job
      description: Read a background job by id.
      parameters:
        - name: job_id
          in: path
          required: true
          description: Job id returned by execute.
          schema:
            type: string
        - name: detail
          in: query
          required: false
          description: Response detail level; compact is the default and full adds transport diagnostics.
          schema:
            type: string
            enum: [compact, full]
        - name: ack
          in: query
          required: false
          description: Remove completed or failed job result after reading.
          schema:
            type: boolean
            default: false
      responses:
        "200":
          description: MCP job status and optional result
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/Job"
  /webhooks/v1/{route}:
    post:
      operationId: webhookIngress
      summary: Accept one authenticated webhook event
      description: The configured route selects the target action; the event cannot select a target or callback URL.
      security:
        - webhookToken: []
      parameters:
        - name: route
          in: path
          required: true
          schema:
            type: string
      requestBody:
        required: true
        content:
          application/json: {}
      responses:
        "202":
          description: Accepted webhook job
  /webhook-jobs/{job_id}:
    get:
      operationId: webhookJob
      summary: Read an authenticated webhook job
      security:
        - webhookToken: []
      parameters:
        - name: job_id
          in: path
          required: true
          schema:
            type: string
      responses:
        "200":
          description: Durable webhook job state
  /admin/api/webhook-jobs/{job_id}:
    get:
      operationId: getAdminWebhookJob
      summary: Read one webhook job with operator authentication
      parameters:
        - name: job_id
          in: path
          required: true
          schema: {type: string}
      responses:
        "200":
          description: Durable webhook job state
  /webhook-routes:
    get:
      operationId: listWebhookRoutes
      summary: List secret-free webhook route metadata
      responses:
        "200":
          description: Route metadata without secrets
    post:
      operationId: createWebhookRoute
      summary: Create an operator-owned fixed-target webhook route
      parameters:
        - name: X-GPTAdmin-Approval-ID
          in: header
          required: false
          schema: {type: string}
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: "#/components/schemas/WebhookRoute"
      responses:
        "201":
          description: Created route metadata without secrets
  /webhook-routes/{route}:
    put:
      operationId: replaceWebhookRoute
      summary: Replace an operator-owned webhook route
      parameters:
        - name: route
          in: path
          required: true
          schema: {type: string}
        - name: X-GPTAdmin-Approval-ID
          in: header
          required: false
          schema: {type: string}
      requestBody:
        required: true
        content:
          application/json:
            schema:
              $ref: "#/components/schemas/WebhookRoute"
      responses:
        "200":
          description: Updated route metadata without secrets
    delete:
      operationId: deleteWebhookRoute
      summary: Delete an operator-owned webhook route
      parameters:
        - name: route
          in: path
          required: true
          schema: {type: string}
        - name: X-GPTAdmin-Approval-ID
          in: header
          required: false
          schema: {type: string}
      responses:
        "204":
          description: Route deleted
  /proxy-control/v1/request:
    post:
      operationId: networkProxyRequest
      summary: Request a bounded Network Tunnel capability
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [profile_id, policy]
              properties:
                profile_id: {type: string}
                policy: {type: object, additionalProperties: true}
      responses:
        "201": {description: Pending capability}
  /proxy-control/v1/approve:
    post:
      operationId: networkProxyApprove
      summary: Approve a pending Network Tunnel capability
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [capability_id]
              properties:
                capability_id: {type: string}
      responses:
        "200": {description: Active capability}
  /proxy-control/v1/issue:
    post:
      operationId: networkProxyIssue
      summary: Issue one client and one agent stream grant
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [capability_id, target]
              properties:
                capability_id: {type: string}
                target: {type: string}
      responses:
        "200": {description: Short-lived role-bound grants}
  /proxy-control/v1/open:
    post:
      operationId: networkProxyOpen
      summary: Consume a one-time stream grant
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [token, role]
              properties:
                token: {type: string}
                role: {type: string, enum: [client, agent]}
      responses:
        "200": {description: Consumed grant metadata without the bearer token}
  /proxy-control/v1/status:
    get:
      operationId: networkProxyStatus
      summary: Read Network Tunnel capability state
      parameters:
        - name: capability_id
          in: query
          required: true
          schema: {type: string}
      responses:
        "200": {description: Capability state}
  /proxy-control/v1/revoke:
    post:
      operationId: networkProxyRevoke
      summary: Revoke and drain a Network Tunnel capability
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [capability_id]
              properties:
                capability_id: {type: string}
      responses:
        "200": {description: Draining capability}
components:
  securitySchemes:
    bearerAuth:
      type: http
      scheme: bearer
    webhookToken:
      type: http
      scheme: bearer
  schemas:
    WebhookRoute:
      type: object
      additionalProperties: false
      required: [id, action]
      properties:
        id: {type: string}
        token: {type: string, writeOnly: true}
        hmac_secret: {type: string, writeOnly: true}
        signature_version: {type: string, enum: [v1, v2]}
        max_skew_seconds: {type: integer, minimum: 1}
        action:
          type: object
          additionalProperties: false
          required: [kind, target]
          properties:
            kind: {type: string, enum: [mcp, prompt, shell]}
            target: {type: string}
            approval_mode: {type: string, enum: [ask_before_write, bounded_autonomous]}
            tool: {type: string}
            arguments: {type: object, additionalProperties: true}
            prompt: {type: string}
            prompt_arg: {type: string}
            command: {type: string}
            cwd: {type: string}
        callback:
          type: object
          additionalProperties: false
          required: [url]
          properties:
            url: {type: string}
            token: {type: string, writeOnly: true}
            hmac_secret: {type: string, writeOnly: true}
    ApprovalRequired:
      type: object
      additionalProperties: false
      required: [status, approval_id, expires_at, target, tool]
      properties:
        status:
          type: string
          enum: [approval_required]
        approval_id:
          type: string
          description: Opaque one-time approval handle; never a copy of the request arguments.
        expires_at:
          type: string
          format: date-time
        target:
          type: string
        tool:
          type: string
        message:
          type: string
    BoundedAutonomousLimit:
      type: object
      additionalProperties: false
      required: [status, retry_at, limit, window]
      properties:
        status:
          type: string
          enum: [bounded_autonomous_limit]
        retry_at:
          type: string
          format: date-time
        limit:
          type: integer
          minimum: 1
        window:
          type: string
        message:
          type: string
    DiscoverResponse:
      type: object
      additionalProperties: false
      required: [servers]
      properties:
        servers:
          type: array
          items:
            $ref: "#/components/schemas/McpServer"
    McpServer:
      type: object
      additionalProperties: true
      required: [server_id, name, kind, status]
      properties:
        server_id:
          type: string
          description: Target id to use in schema and execute.
        name:
          type: string
        kind:
          type: string
          enum: [real_mcp, virtual_shell, virtual_hub, hub]
        transport:
          type: string
          nullable: true
        status:
          type: string
          enum: [online, offline, stale]
        last_seen:
          type: number
          nullable: true
        capabilities:
          type: array
          items:
            type: string
        meta:
          type: object
          additionalProperties: true
    SchemaRequest:
      type: object
      additionalProperties: false
      required: [target]
      properties:
        tool: {type: string, description: Exact tool name; omit for summaries}
        detail: {type: string, enum: [compact, full]}
        target:
          type: string
          description: Target id from discover. Never use "default".
        timeout:
          type: integer
          nullable: true
          minimum: 1
          maximum: 35
          default: 30
        background:
          type: boolean
          default: false
    ExecuteRequest:
      type: object
      additionalProperties: true
      required: [target, tool]
      properties:
        target:
          type: string
          description: Target id from discover. Never use "default".
        tool:
          type: string
          description: Tool name from schema.
        tool_name:
          type: string
        arguments:
          type: object
          additionalProperties: true
          default: {}
        args:
          type: object
          additionalProperties: true
          default: {}
        args_json:
          type: string
          description: JSON object encoded as a string; universal fallback for Actions clients that cannot expose free-form object fields.
        cmd:
          type: string
          nullable: true
        query:
          type: string
          nullable: true
        cwd:
          type: string
          nullable: true
        timeout:
          type: integer
          nullable: true
          minimum: 1
          maximum: 86400
          description: Tool execution timeout in seconds when the selected tool supports it. This does not control the Actions HTTP wait; long calls return a job_id/task_id after the bounded synchronous wait window.
        background:
          type: boolean
          default: false
        idempotency_key:
          type: string
          minLength: 1
          maxLength: 200
          description: Reuse only for the same operation.
        schema_version:
          type: string
          deprecated: true
          description: Optional compatibility/cache hint from a prior schema response. It is not required for execution and stale values do not block a call.
        schema_digest_sha256:
          type: string
          minLength: 64
          maxLength: 64
          pattern: '^[a-f0-9]{64}$'
          deprecated: true
          description: Optional compatibility/cache hint from a prior schema response. It is not an authorization gate and stale values do not block execution.
    Result:
      type: object
      additionalProperties: true
      required: [server_id, status]
      properties:
        server_id:
          type: string
        status:
          type: string
          enum: [completed, running, failed, running_or_unknown]
        response:
          type: object
          nullable: true
          description: Tool/schema responses may include schema_version and schema_digest_sha256 as optional cache/debug metadata.
          additionalProperties: true
        background:
          type: boolean
        job_id:
          type: string
          nullable: true
        message:
          type: string
          nullable: true
        error:
          type: object
          nullable: true
          additionalProperties: true
    Job:
      type: object
      additionalProperties: true
      required: [job_id, status]
      properties:
        job_id:
          type: string
        status:
          type: string
          enum: [queued, running, completed, failed, orphaned, running_or_unknown]
        server_id:
          type: string
          nullable: true
        response:
          type: object
          nullable: true
          additionalProperties: true
        error:
          type: object
          nullable: true
          additionalProperties: true
        acked:
          type: boolean
          default: false
    McpError:
      type: object
      additionalProperties: true
      properties:
        message:
          type: string
          nullable: true
        code:
          type: string
          nullable: true
`, origin)
	b := []byte(yaml)
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// defaultCustomGPTActionsOpenAPI deliberately stays limited to the relay
// workflow. Optional network-proxy and webhooks capabilities are exposed only
// after enablement as normal per-server virtual MCP schemas.
func defaultCustomGPTActionsOpenAPI(origin string) string {
	return fmt.Sprintf(`openapi: 3.1.0
info:
  title: Bez Hands MCP Relay
  version: "1.0.0"
  description: "Custom GPT relay workflow: discover, schema, execute, then poll a background job when needed. Optional capabilities are separate virtual MCP servers."
servers:
  - url: %s
security:
  - bearerAuth: []
paths:
  /mcp-relay/servers:
    get:
      operationId: discover
      summary: Discover targets
      parameters:
        - name: query
          in: query
          schema: {type: string}
          description: Match target id or name.
        - name: status
          in: query
          schema: {type: string}
          description: Filter targets by status.
        - name: detail
          in: query
          schema: {type: string, enum: [compact, full]}
      responses:
        "200": {description: Available MCP servers}
  /mcp-relay/expand:
    post:
      operationId: expand
      summary: Read saved operation details without reexecuting
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [id]
              properties:
                id: {type: string}
                path: {type: string, description: JSON Pointer}
                offset: {type: integer, minimum: 0}
                limit: {type: integer, minimum: 1, maximum: 16000}
              additionalProperties: false
      responses:
        "200": {description: Saved data or UTF-8 page; expires after 30 minutes or eviction/restart}
  /mcp-relay/tools:
    post:
      operationId: schema
      summary: Get target schema
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [target]
              properties:
                tool: {type: string, description: Exact tool name; omit for summaries}
                detail: {type: string, enum: [compact, full]}
                target: {type: string, description: 'Target id to use in schema and execute. Never use target="default".'}
              additionalProperties: false
      responses:
        "200": {description: Tool list}
  /mcp-relay/call:
    post:
      operationId: execute
      summary: Execute one tool on one selected target
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              anyOf:
                - required: [ref]
                - required: [target, tool]
              properties:
                ref: {type: string, description: call_ref returned by exact schema or expand}
                target: {type: string, description: 'Target id to use in schema and execute. Never use target="default".'}
                tool: {type: string, description: "Tool name from schema."}
                tool_name: {type: string}
                args: {type: object, additionalProperties: true}
                arguments: {type: object, additionalProperties: true}
                args_json: {type: string, description: "JSON object string fallback for arbitrary tool arguments."}
                cmd: {type: string}
                query: {type: string}
                cwd: {type: string}
                idempotency_key: {type: string}
                detail: {type: string, enum: [compact, full], description: "Full includes transport diagnostics."}
              additionalProperties: true
      responses:
        "200": {description: Tool result or background job}
        "428": {description: Approval required}
  /mcp-relay/job/{job_id}:
    get:
      operationId: job
      summary: Read a background job
      parameters:
        - name: job_id
          in: path
          required: true
          schema: {type: string}
        - name: detail
          in: query
          required: false
          description: Response detail level; compact is the default and full adds transport diagnostics.
          schema: {type: string, enum: [compact, full]}
        - name: ack
          in: query
          required: false
          description: Remove completed or failed job result after reading.
          schema: {type: boolean, default: false}
      responses:
        "200": {description: Job status}
components:
  # Custom GPT requires a non-empty schemas object; an inline empty YAML map
  # is rejected by its OpenAPI importer.
  schemas:
    EmptyObject:
      type: object
      properties: {}
  securitySchemes:
    bearerAuth:
      type: http
      scheme: bearer
`, yamlQuote(origin))
}
func (s *Server) shellmcpArtifactPath() string {
	return filepath.Join(s.cfg.ArtifactDir, "gptadmin-shellmcp.tar.gz")
}

type shellmcpArtifactMetadata struct {
	Component    string `json:"component"`
	BuildVersion int    `json:"build_version"`
	GitCommit    string `json:"git_commit"`
	SHA256       string `json:"sha256"`
}

func (s *Server) loadShellMCPArtifactMetadata() (shellmcpArtifactMetadata, error) {
	path := filepath.Join(s.cfg.ArtifactDir, "gptadmin-shellmcp.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return shellmcpArtifactMetadata{}, fmt.Errorf("read %s: %w", path, err)
	}
	if len(raw) > 64*1024 {
		return shellmcpArtifactMetadata{}, errors.New("shellmcp artifact metadata exceeds 64 KiB")
	}
	var metadata shellmcpArtifactMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return shellmcpArtifactMetadata{}, fmt.Errorf("decode shellmcp artifact metadata: %w", err)
	}
	metadata.Component = strings.TrimSpace(metadata.Component)
	metadata.GitCommit = strings.TrimSpace(metadata.GitCommit)
	metadata.SHA256 = strings.ToLower(strings.TrimSpace(metadata.SHA256))
	if metadata.Component != "shellmcp" {
		return shellmcpArtifactMetadata{}, errors.New("shellmcp artifact metadata has invalid component")
	}
	if metadata.BuildVersion <= 0 {
		return shellmcpArtifactMetadata{}, errors.New("shellmcp artifact metadata has invalid build_version")
	}
	if metadata.GitCommit == "" {
		return shellmcpArtifactMetadata{}, errors.New("shellmcp artifact metadata has empty git_commit")
	}
	decodedSHA, err := hex.DecodeString(metadata.SHA256)
	if err != nil || len(decodedSHA) != sha256.Size {
		return shellmcpArtifactMetadata{}, errors.New("shellmcp artifact metadata has invalid sha256")
	}
	return metadata, nil
}

func (s *Server) shellmcpArtifactManifest(w http.ResponseWriter, r *http.Request) {
	artifact := s.shellmcpArtifactPath()
	st, err := os.Stat(artifact)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "shellmcp artifact not found: " + artifact})
		return
	}
	sha, err := sha256File(artifact)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	metadata, err := s.loadShellMCPArtifactMetadata()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	if metadata.SHA256 != strings.ToLower(sha) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "shellmcp artifact metadata sha256 does not match archive"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"component": metadata.Component, "build_version": metadata.BuildVersion, "git_commit": metadata.GitCommit, "sha256": sha, "size": st.Size(), "url": s.origin(r) + "/artifacts/shellmcp.tar.gz"})
}

func (s *Server) shellmcpArtifactDownload(w http.ResponseWriter, r *http.Request) {
	artifact := s.shellmcpArtifactPath()
	if _, err := os.Stat(artifact); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "shellmcp artifact not found: " + artifact})
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="gptadmin-shellmcp.tar.gz"`)
	http.ServeFile(w, r, artifact)
}

func (s *Server) androidShellmcpBinaryPath() string {
	return filepath.Join(s.cfg.ArtifactDir, "android-arm64", "bin", "shellmcp")
}

func (s *Server) androidShellmcpBuildVersion() (int, error) {
	versionPath := filepath.Join(s.cfg.ArtifactDir, "gptadmin-android-arm64.version")
	raw, err := os.ReadFile(versionPath)
	if err != nil {
		return 0, fmt.Errorf("read Android artifact version: %w", err)
	}
	version, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("invalid Android artifact version %q", strings.TrimSpace(string(raw)))
	}
	return version, nil
}

func (s *Server) androidShellmcpArtifactManifest(w http.ResponseWriter, r *http.Request) {
	binary := s.androidShellmcpBinaryPath()
	st, err := os.Stat(binary)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Android shellmcp binary not found: " + binary})
		return
	}
	version, err := s.androidShellmcpBuildVersion()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	sha, err := sha256File(binary)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"component": "shellmcp-android-arm64", "build_version": version, "sha256": sha, "size": st.Size(), "url": s.origin(r) + "/artifacts/shellmcp-android-arm64.bin"})
}

func (s *Server) androidShellmcpArtifactDownload(w http.ResponseWriter, r *http.Request) {
	binary := s.androidShellmcpBinaryPath()
	if _, err := os.Stat(binary); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Android shellmcp binary not found: " + binary})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="shellmcp-android-arm64"`)
	http.ServeFile(w, r, binary)
}

func (s *Server) serversList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	s.mu.Lock()
	servers := []map[string]any{}
	for _, a := range s.agents {
		if strings.HasPrefix(a.AgentID, "shell:") {
			servers = append(servers, map[string]any{"name": strings.TrimPrefix(a.AgentID, "shell:"), "server_id": a.AgentID, "status": a.Status, "last_seen": a.LastSeen, "mode": a.Transport, "meta": a.Meta})
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"servers": servers, "count": len(servers)})
}

func (s *Server) bulkExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	response, status := s.fleetExecForRequest(r, req, false)
	writeJSON(w, status, response)
}

func fleetExecFingerprint(targets []string, req map[string]any) (string, error) {
	normalizedTargets := make([]string, 0, len(targets))
	for _, target := range targets {
		name := strings.TrimSpace(strings.TrimPrefix(target, "shell:"))
		if name != "" {
			normalizedTargets = append(normalizedTargets, "shell:"+name)
		}
	}
	sort.Strings(normalizedTargets)
	payload := struct {
		Operation string   `json:"operation"`
		Targets   []string `json:"targets"`
		Cmd       string   `json:"cmd"`
		Cwd       string   `json:"cwd,omitempty"`
		Timeout   int      `json:"timeout,omitempty"`
	}{Operation: "fleetExec", Targets: normalizedTargets, Cmd: firstString(req, "cmd", "command"), Cwd: firstString(req, "cwd"), Timeout: intFromAny(req["timeout"])}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}

func (s *Server) reserveFleetIdempotency(r *http.Request, key, fingerprint string) (*idempotencyEntry, map[string]any, int, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil, 0, false
	}
	if len(key) > idempotencyKeyMax {
		return nil, map[string]any{"detail": fmt.Sprintf("idempotency_key must be at most %d characters", idempotencyKeyMax)}, http.StatusBadRequest, true
	}
	authorization := ""
	if r != nil {
		authorization = r.Header.Get("Authorization")
	}
	entryKey := sha256Hex([]byte(authorization)) + ":fleet:" + key
	if s.cfg.ConfigDir != "" {
		decision, err := s.reserveDurableTaskRequest(entryKey, fingerprint)
		if err != nil {
			return nil, taskPersistenceFailure(err), http.StatusServiceUnavailable, true
		}
		if decision.replay {
			return nil, decision.response, decision.status, true
		}
	}
	s.mu.Lock()
	now := time.Now()
	for existingKey, entry := range s.idempotency {
		if now.Sub(entry.CreatedAt) > idempotencyTTL {
			delete(s.idempotency, existingKey)
		}
	}
	if entry := s.idempotency[entryKey]; entry != nil {
		if entry.Fingerprint != fingerprint {
			s.mu.Unlock()
			return nil, map[string]any{"detail": "idempotency_key was already used for a different fleet operation"}, http.StatusConflict, true
		}
		done := entry.Done
		s.mu.Unlock()
		select {
		case <-done:
			s.mu.Lock()
			response, status := cloneMap(entry.Response), entry.Status
			s.mu.Unlock()
			return nil, response, status, true
		case <-time.After(s.cfg.DefaultTimeout):
			return nil, map[string]any{"status": "running", "idempotency_key": key, "message": "the original fleet operation is still being created"}, http.StatusAccepted, true
		}
	}
	if len(s.idempotency) >= idempotencyMaxSize {
		for existingKey, existingEntry := range s.idempotency {
			select {
			case <-existingEntry.Done:
				delete(s.idempotency, existingKey)
			default:
			}
			if len(s.idempotency) < idempotencyMaxSize {
				break
			}
		}
		if len(s.idempotency) >= idempotencyMaxSize {
			s.mu.Unlock()
			return nil, map[string]any{"detail": "idempotency store is temporarily full; retry later"}, http.StatusTooManyRequests, true
		}
	}
	entry := &idempotencyEntry{Key: entryKey, Fingerprint: fingerprint, CreatedAt: now, Done: make(chan struct{})}
	s.idempotency[entryKey] = entry
	s.mu.Unlock()
	return entry, nil, 0, false
}

func (s *Server) finishFleetIdempotency(entry *idempotencyEntry, response map[string]any, status int) error {
	if entry == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.ConfigDir != "" {
		if err := s.withTaskDatabase(func(t *taskTransaction) error { return t.finishRequest(entry.Key, response, status) }); err != nil {
			return err
		}
	}
	entry.JobID = firstString(response, "task_id", "job_id")
	entry.Response = cloneMap(response)
	entry.Status = status
	select {
	case <-entry.Done:
	default:
		close(entry.Done)
	}
	return nil
}

func (s *Server) fleetExecForRequest(r *http.Request, req map[string]any, taskMode bool) (map[string]any, int) {
	r = requestWithInstructionContext(r, req)
	if failure := s.requireInstructionContext(r, "hub", "fleetExec"); failure != nil {
		return failure, http.StatusPreconditionRequired
	}
	req = withoutInstructionContext(req)
	cmd := firstString(req, "cmd", "command")
	if cmd == "" {
		return map[string]any{"ok": false, "error": "missing cmd"}, http.StatusBadRequest
	}
	targets := []string{}
	if arr, ok := req["servers"].([]any); ok {
		for _, item := range arr {
			if v, ok := item.(string); ok && strings.TrimSpace(v) != "" {
				targets = append(targets, v)
			}
		}
	}
	if len(targets) == 0 {
		s.mu.Lock()
		for _, a := range s.agents {
			if strings.HasPrefix(a.AgentID, "shell:") && a.Status == "online" {
				targets = append(targets, strings.TrimPrefix(a.AgentID, "shell:"))
			}
		}
		s.mu.Unlock()
	}
	var idemEntry *idempotencyEntry
	if taskMode {
		if key := firstString(req, "idempotency_key"); key != "" {
			fingerprint, err := fleetExecFingerprint(targets, req)
			if err != nil {
				return map[string]any{"detail": "fleet operation cannot be serialized for idempotency"}, http.StatusBadRequest
			}
			entry, replay, replayStatus, handled := s.reserveFleetIdempotency(r, key, fingerprint)
			if handled {
				return replay, replayStatus
			}
			idemEntry = entry
		}
	}
	results := map[string]any{}
	responseStatus := http.StatusOK
	approvalID := firstString(req, "approval_id")
	approvalIDs := mapValue(req["approval_ids"])
	parentID, parentCreated := s.newOwnerTaskID(s.localReadbackOwnerID())
	children := []any{}
	for _, srv := range targets {
		target := "shell:" + strings.TrimPrefix(srv, "shell:")
		if !profileAllowsTarget(r, target) || !profileAllowsTool(r, "shell_exec") {
			results[srv] = map[string]any{"status": "failed", "error": "access profile denies this target or tool"}
			if responseStatus < http.StatusForbidden {
				responseStatus = http.StatusForbidden
			}
			continue
		}
		args := map[string]any{"cmd": cmd, "cwd": firstString(req, "cwd"), "timeout": req["timeout"]}
		serverApprovalID := firstString(approvalIDs, srv, target)
		if serverApprovalID == "" {
			serverApprovalID = approvalID
		}
		if serverApprovalID != "" {
			args["approval_id"] = serverApprovalID
		}
		policyRequest := inheritInstructionCaller(r, requestWithAutomationProfile(r, "fleet-exec", target, "shell_exec", approvalModeAskBeforeWrite))
		result, status := s.executeMCPTool(policyRequest, target, "shell_exec", args, true, s.cfg.DefaultTimeout, "")
		if taskMode && status == http.StatusPreconditionRequired && firstString(result, "status") == "approval_required" {
			cleanArgs, _ := approvalArguments(args)
			result = s.createApprovalShellTask(policyRequest, target, "shell_exec", cleanArgs, result)
			status = taskResponseStatus(result)
		}
		results[srv] = result
		if status > responseStatus {
			responseStatus = status
		}
		if childID := firstString(result, "job_id", "task_id", "taskId"); childID != "" {
			children = append(children, childID)
		}
	}
	response := map[string]any{"ok": responseStatus < http.StatusBadRequest, "results": results}
	if len(children) > 0 {
		parent := &relayJob{
			ID: parentID, AgentID: "hub", Method: "task/group", CreatedAt: parentCreated, Status: "running",
			TraceID: requestTraceID(r), TraceParent: requestTraceParent(r),
			Params: map[string]any{"label": "fleetExec", "children": children},
		}
		s.mu.Lock()
		changedIDs := []string{parentID}
		for _, raw := range children {
			if id, ok := raw.(string); ok {
				changedIDs = append(changedIDs, id)
			}
		}
		change := s.beginTaskMutationLocked(changedIDs...)
		var ownerErr error
		parent.OwnerID, ownerErr = s.ensureTaskOwnerLocked()
		if ownerErr != nil {
			s.mu.Unlock()
			failure := taskPersistenceFailure(ownerErr)
			failure["results"] = results
			return failure, http.StatusServiceUnavailable
		}
		if idemEntry != nil {
			parent.RequestKey = idemEntry.Key
		}
		s.relayJobs[parentID] = parent
		for _, rawID := range children {
			id, _ := rawID.(string)
			if child := s.shellJobs[id]; child != nil {
				child.ParentTaskID = parentID
			}
			if child := s.relayJobs[id]; child != nil && child != parent {
				child.ParentTaskID = parentID
			}
		}
		s.refreshTaskGroupLocked(parent)
		if err := change.commit(); err != nil {
			s.mu.Unlock()
			failure := taskPersistenceFailure(err)
			failure["results"] = results
			return failure, http.StatusServiceUnavailable
		}
		parentStatus := parent.Status
		s.mu.Unlock()
		response["task_id"] = parentID
		response["job_id"] = parentID
		response["background"] = true
		response["status"] = parentStatus
	}
	if err := s.finishFleetIdempotency(idemEntry, response, responseStatus); err != nil {
		failure := taskPersistenceFailure(err)
		failure["results"] = results
		return failure, http.StatusServiceUnavailable
	}
	return response, responseStatus
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var beat map[string]any
	if err := readJSON(r, &beat); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	name := firstString(beat, "name", "server_name", "host", "hostname")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing heartbeat name"})
		return
	}
	agentID := "shell:" + name
	now := nowFloat()
	meta := cloneMap(beat)
	delete(meta, "name")
	delete(meta, "server_name")
	delete(meta, shellTokenHashMetaKey)
	delete(meta, "self_enrolled")
	delete(meta, "file_stream_version")
	delete(meta, "identity_unknown")
	delete(meta, "identity_missing_reason")
	mode := firstString(beat, "mode")
	transport := mode
	if transport == "" {
		transport = "webhook"
	}
	identity := shellIdentityFromMap(meta)
	s.mu.Lock()
	localToken := s.localExecutorTokens[agentID]
	if s.remoteMemberExecutorLocked(agentID) && r.Context().Value(attestedVoterKey{}) != agentID {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "member heartbeat requires enrolled executor"})
		return
	}
	if !s.localExecutorMatchesLocked(agentID, identity) || (localToken != "" && !tokenMatches(r, localToken)) {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "local executor identity mismatch"})
		return
	}
	// Only the embedded Hub can serve the streaming route. Preserve its
	// capability when the authenticated executor replaces the registry row.
	if localToken != "" && s.fileShareExecutor != nil {
		meta["file_stream_version"] = 1
	}
	approved := s.shellIdentityApprovedLocked(agentID, identity)
	if known := s.agents[agentID]; known != nil && firstString(known.Meta, shellTokenHashMetaKey) != "" {
		if !s.pendingShellEnrollmentAllowedLocked(name, r) {
			s.mu.Unlock()
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "heartbeat credential does not own executor"})
			return
		}
		meta[shellTokenHashMetaKey] = known.Meta[shellTokenHashMetaKey]
		meta["self_enrolled"] = known.Meta["self_enrolled"]
		approved = approved && truthyAny(known.Meta["approved"])
	}
	meta["approved"] = approved
	status := "online"
	if !approved {
		status = "awaiting_approval"
	}
	newAgent := &Agent{AgentID: agentID, Name: "Shell: " + name, Kind: "virtual_shell", Transport: transport, Status: status, LastSeen: now, Capabilities: []string{"shell", "system", "tasks", "logs"}, Meta: meta}
	if old := s.agents[agentID]; old != nil {
		pin := pendingShellPin(newAgent)
		if pin.id != "" && pin.fingerprint != "" && pin == pendingShellPin(old) {
			mergeShellIdentity(meta, old.Meta)
			if _, present := meta["executor_meta"]; !present && old.Meta["executor_meta"] != nil {
				meta["executor_meta"] = old.Meta["executor_meta"]
			}
			if _, recorded := old.Meta["identity_unknown"]; recorded {
				syncShellIdentityRecord(meta, old.Meta)
			}
		}
	}
	s.prepareAgentLocked(newAgent)
	s.agents[agentID] = newAgent
	auditName := "heartbeat"
	if !approved {
		auditName = "heartbeat_awaiting_approval"
	}
	s.addAuditLocked(auditName, map[string]any{"agent_id": agentID, "transport": transport})
	if err := s.saveObservedRegistryLocked(); err != nil {
		log.Printf("registry state save failed: %v", err)
	}
	if err := s.saveFailoverStateBundleLocked(); err != nil {
		log.Printf("failover state save failed: %v", err)
	}
	runtimeSettings := s.shellRuntimeSettingsLocked()
	s.mu.Unlock()
	s.announceRevocations(runtimeSettings)
	s.refreshSearchCatalogHeartbeat(agentID)
	responseStatus := "registered"
	if !approved {
		responseStatus = "awaiting_approval"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": agentID, "status": responseStatus, "runtime_settings": runtimeSettings})
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request) {
	trim := strings.TrimPrefix(r.URL.Path, "/queue/")
	parts := strings.Split(strings.Trim(trim, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "missing queue name"})
		return
	}
	name, _ := url.PathUnescape(parts[0])
	origin := s.memberQuorumHubs.Current()
	if origin == "" {
		origin = s.memberPollOriginFallback()
	}
	if s.quorumNode != nil {
		origin = ""
	}
	if len(parts) == 2 && parts[1] == "durable-capability" && r.Method == http.MethodGet {
		s.mu.Lock()
		if r.Header.Get(selfEnrollTokenHeader) != "" {
			s.touchShellPollLocked(name, r)
		}
		local := s.localExecutors["shell:"+name] != nil && tokenMatches(r, s.localExecutorTokens["shell:"+name])
		allowed := s.executorOwnsQueueCredentialLocked(r, name)
		credentialClass := durableProbeNoCredential
		if !allowed {
			if s.localExecutorTokens["shell:"+name] != "" {
				credentialClass = durableProbeLocalCredential
			} else if a := s.agents["shell:"+name]; a != nil && firstString(a.Meta, shellTokenHashMetaKey) != "" {
				credentialClass = durableProbeBoundCredential
			}
		}
		s.mu.Unlock()
		if !allowed {
			s.durableProbeDiagnostic.denied(r, durableProbeQueueOwnership, credentialClass, http.StatusUnauthorized)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
			return
		}
		if origin != "" && local {
			// The writer answers for its own queue. Its silence must not stop this
			// Hub's executor from taking work that is already queued here.
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			answer := httptest.NewRecorder()
			s.proxyMemberRequest(answer, r.WithContext(ctx), origin, true)
			if answer.Code < http.StatusInternalServerError {
				maps.Copy(w.Header(), answer.Header())
				w.WriteHeader(answer.Code)
				_, _ = w.Write(answer.Body.Bytes())
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"durable_accept": 1})
		return
	}
	if len(parts) == 2 && parts[1] == "history" && r.Method == http.MethodPost {
		if origin != "" && s.proxyMemberResult(w, r, name, origin) {
			return
		}
		s.receiveHistory(w, r, name)
		return
	}
	if origin != "" && len(parts) == 2 && r.Method == http.MethodPost &&
		(parts[1] == "result" || parts[1] == "progress" || parts[1] == "accept" || parts[1] == "reject" || parts[1] == "reject-invalid-env" || parts[1] == "acl-check" || parts[1] == "child-task-resume") && s.proxyMemberResult(w, r, name, origin) {
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		s.pollShellQueue(w, r, name)
		return
	}
	if len(parts) == 2 && (parts[1] == "result" || parts[1] == "progress" || parts[1] == "accept" || parts[1] == "reject" || parts[1] == "reject-invalid-env" || parts[1] == "child-task-resume") && r.Method == http.MethodPost {
		s.shellQueueResult(w, r, name)
		return
	}
	if len(parts) == 2 && parts[1] == "acl-check" && r.Method == http.MethodPost {
		s.shellQueueFilesystemACLCheck(w, r, name)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"detail": "not found"})
}

func (s *Server) shellQueueFilesystemACLCheck(w http.ResponseWriter, r *http.Request, name string) {
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "filesystem ACL state unavailable"})
		return
	}
	var check struct {
		ID              string `json:"id"`
		ToolName        string `json:"tool_name"`
		ArgumentsSHA256 string `json:"args_sha256"`
	}
	if err := readJSON(r, &check); err != nil || check.ID == "" || check.ToolName == "" || check.ArgumentsSHA256 == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid filesystem ACL check"})
		return
	}
	s.mu.Lock()
	if err := s.refreshTaskRecordsLocked(check.ID); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable"})
		return
	}
	job := s.shellJobs[check.ID]
	if job == nil || job.Server != canonicalShellQueueName(name) {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "filesystem ACL job belongs to another executor"})
		return
	}
	if !s.executorOwnsReceiptLocked(r, job.Server) {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "executor credential does not own filesystem ACL job"})
		return
	}
	if job.Status != "running" || job.FilesystemACL == nil || job.ToolName != check.ToolName {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "filesystem ACL job is not active"})
		return
	}
	if job.FilesystemACL.Version == fullInspectionACLVersion && !s.inspectionExecutorCredentialBoundLocked(r, job.Server) {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "full inspection requires an executor-bound queue credential"})
		return
	}
	if err := s.validateFilesystemACLJobLocked(job, check.ArgumentsSHA256); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	policy := cloneFilesystemACLPolicy(job.FilesystemACL)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"filesystem_acl": policy})
}

func (s *Server) shellQueuePollMaxLocked() time.Duration {
	configured := s.cfg.PollMaxTimeout
	setting := time.Duration(s.hubSettingIntLocked("shell_queue_long_poll_seconds")) * time.Second
	if configured > 0 && configured < setting {
		return configured
	}
	return setting
}

func (s *Server) shellRuntimeSettingsLocked() map[string]any {
	desired := s.hubSettingIntLocked("fleet_desired_build_version")
	if desired <= 0 {
		desired = intFromAny(BuildVersion)
	}
	settings := map[string]any{
		"queue_long_poll_seconds":      int(s.shellQueuePollMaxLocked() / time.Second),
		"file_transfer_chunk_bytes":    s.hubSettingIntLocked("file_transfer_chunk_bytes"),
		"file_transfer_concurrency":    s.hubSettingIntLocked("file_transfer_concurrency"),
		"file_transfer_expiry_seconds": s.hubSettingIntLocked("file_transfer_expiry_seconds"),
		"queue_retry_seconds":          s.hubSettingIntLocked("shell_queue_retry_seconds"),
		"spool_retention_hours":        s.hubSettingIntLocked("shell_spool_retention_hours"),
		"storage_max_mb":               s.hubSettingIntLocked("shell_storage_max_mb"),
		"call_journal_enabled":         s.hubSettingBoolLocked("call_journal_enabled"),
		"call_journal_max_mb":          s.hubSettingIntLocked("call_journal_max_mb"),
		"outbox_backoff_base_seconds":  s.hubSettingIntLocked("shell_outbox_backoff_base_seconds"),
		"outbox_backoff_cap_seconds":   s.hubSettingIntLocked("shell_outbox_backoff_cap_seconds"),
		"self_repair_enabled":          s.hubSettingBoolLocked("fleet_auto_update_enabled"),
		"desired_build_version":        desired,
		"release_repo":                 "megamen32/gptadmin_opensource",
	}
	return settings
}

// Legacy agents read at most 1 MiB. Updated agents explicitly advertise their
// bounded queue reader; never commit a lease for an envelope they cannot read.
func shellQueueResponseLimit(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("max_response_bytes"))
	if err != nil || n < 1<<20 {
		return 1 << 20
	}
	if n > 64<<20 {
		return 64 << 20
	}
	return n
}

type embeddedQueueKey struct{}

func (s *Server) pollShellQueue(w http.ResponseWriter, r *http.Request, name string) {
	// Executor authentication precedes dispatch; idle polls must not pin auth.
	releaseAuthAdmission(r)
	// A reader-mode ordered member whose identity file lost the hub list
	// drains its local queue first and then forwards the idle poll to the
	// pinned writer origin, so remotely submitted work still reaches the
	// embedded executor.
	fallbackOrigin := s.memberPollOriginFallback()
	embedded, _ := r.Context().Value(embeddedQueueKey{}).(bool)
	if embedded {
		stop := context.AfterFunc(r.Context(), func() {
			s.mu.Lock()
			s.cond.Broadcast()
			s.mu.Unlock()
		})
		defer stop()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	timeout := boundedQueryDuration(r, "timeout", s.shellQueuePollMaxLocked())
	localWindow, remoteSeconds := timeout, 0
	if fallbackOrigin != "" && s.localExecutors["shell:"+name] != nil &&
		tokenMatches(r, s.localExecutorTokens["shell:"+name]) {
		localWindow, remoteSeconds = memberFallbackPollWindows(timeout)
	}
	pollStarted := time.Now()
	deadline := pollStarted.Add(localWindow)
	var fairUntil time.Time
	if !s.executorOwnsQueueCredentialLocked(r, name) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
		return
	}
	if q := r.URL.Query(); q.Has("identity_reply") {
		writeJSON(w, http.StatusOK, map[string]any{"identity_accepted": s.acceptShellIdentityReplyLocked(r, "shell:"+name, q.Get("identity_reply"))})
		return
	}
	if !s.touchShellPollLocked(name, r) {
		writeJSON(w, http.StatusOK, s.pendingShellPollLocked(r, "shell:"+name, timeout))
		return
	}
	if origins := s.quorumExecutorOrigins(); len(origins) > 0 {
		w.Header().Set(hubroute.Header, strings.Join(origins, ","))
	}
	if err := s.recoverQuorumPendingShellLocked(r.Context(), name); err != nil {
		log.Printf("queued shell recovery failed server=%s: %v", name, err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "queued quorum task recovery unavailable; retry"})
		return
	}
	for {
		if r.Context().Err() != nil {
			return
		}
		// A poll admitted before a credential change must not lease later work.
		if !s.executorOwnsQueueCredentialLocked(r, name) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
			return
		}
		if s.stoppingPolls && !embedded {
			writeJSON(w, http.StatusOK, map[string]any{"runtime_settings": s.idleExecutorSettingsLocked(r)})
			return
		}
		if !s.touchShellPollLocked(name, r) {
			writeJSON(w, http.StatusOK, map[string]any{"server_id": "shell:" + name, "status": "awaiting_approval"})
			return
		}
		if r.URL.Query().Get("task_history") == "1" && s.offerHistoryLocked(w, r, name) {
			return
		}
		controlID, err := s.nextDurableTaskControlLocked(name)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task controls unavailable; retry"})
			return
		}
		if controlID != "" {
			if err := s.verifyOwnerDispatch(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, unavailableExecutorQueue(err.Error()))
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": "control_" + controlID, "server": name, "tool_name": "__gptadmin_cancel_task", "arguments": map[string]any{"task_id": controlID}})
			return
		}
		if controls := s.shellControls[name]; len(controls) > 0 {
			if err := s.verifyOwnerDispatch(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, unavailableExecutorQueue(err.Error()))
				return
			}
			control := controls[0]
			s.shellControls[name] = controls[1:]
			writeJSON(w, http.StatusOK, map[string]any{
				"id":        "control_" + control.TaskID,
				"server":    name,
				"tool_name": "__gptadmin_cancel_task",
				"arguments": map[string]any{"task_id": control.TaskID},
			})
			return
		}
		if s.takeParkedPollLocked(w, name, fallbackOrigin != "") {
			return
		}
		if s.memberParkedPolls[name] == nil && memberFairRemoteTurn(len(s.shellQueues[name]) > 0, s.memberPollRemoteNext[name], fallbackOrigin != "", s.ordered != nil && s.ordered.coordinator(), remoteSeconds > 0) {
			// Work that the writer already has goes first now. An idle writer
			// keeps the poll and does not hold the local queue.
			s.memberPollRemoteNext[name] = false
			s.parkPollLocked(r, name, fallbackOrigin, remoteSeconds)
			fairUntil = time.Now().Add(memberFairWait)
		}
		if wait := time.Until(fairUntil); wait > 0 && s.memberParkedPolls[name] != nil {
			waitCond(s.cond, wait)
			continue
		}
		if q := s.shellQueues[name]; len(q) > 0 {
			var readError error
			choice, err := chooseShellQueueEnvelope(q, shellQueueResponseLimit(r), func(id string) ([]byte, bool, error) {
				if err := r.Context().Err(); err != nil {
					return nil, false, err
				}
				if err := s.refreshTaskRecordsLocked(id); err != nil {
					readError = err
					return nil, false, err
				}
				job := s.shellJobs[id]
				if job == nil || job.Status != "queued" {
					return nil, false, nil
				}
				if job.originalPush || job.quorumPendingUnmaterialized && job.sequenceAdmissionSelector != "" {
					return nil, false, errOriginalPushReserved
				}
				if !s.localShellReceiptMatchesLocked(r, job) {
					// A pinned transfer can be isolated, but an ordinary
					// credential or receipt mismatch still fails closed.
					if !fileTransferMachineMatches(job.ToolName, job.MachineID, s.taskMachineIdentityLocked("shell:"+job.Server)) {
						return nil, false, errShellQueueMachineChanged
					}
					return nil, false, errExecutorUnavailable
				}
				if job.RequestKey != "" && r.URL.Query().Get("durable_accept") != "1" {
					return nil, false, errDurableAcceptanceCapability
				}
				if expired, err := s.expireQueuedRequestLocked(id, job.CreatedAt); err != nil {
					readError = err
					return nil, false, err
				} else if expired {
					return nil, false, nil
				}
				// Keyed offers can already have been delivered while still
				// queued. Only the authenticated executor's reject endpoint
				// confirms a malformed durable offer before acceptance.
				if job.RequestKey == "" && verifiedMalformedShellQueueEnvironment(job) {
					if !s.localShellDeliveryFencedLocked(job) {
						if err := s.verifyOwnerDispatch(r.Context()); err != nil {
							readError = err
							return nil, false, err
						}
					}
					if err := s.refuseMalformedShellQueueEnvironmentLocked(job); err != nil {
						readError = err
						return nil, false, err
					}
					return nil, false, nil
				}
				encoded, err := s.encodeShellQueueJobLocked(job, r)
				return encoded, true, err
			})
			if r.Context().Err() != nil {
				return
			}
			if err != nil {
				if errors.Is(err, errExecutorUnavailable) {
					writeJSON(w, http.StatusForbidden, map[string]any{"detail": "job belongs to another executor"})
				} else if readError != nil {
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
				} else {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "queue payload cannot be encoded; job remains queued"})
				}
				return
			}
			if choice.ID == "" {
				s.shellQueues[name] = choice.Queue
				if choice.NeedsDurableAcceptance {
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "executor requires recoverable acceptance support", "retryable": true, "executed": false})
				} else if choice.NeedsReceiptRedaction {
					writeJSON(w, http.StatusOK, map[string]any{"runtime_settings": s.idleExecutorSettingsLocked(r), "required_receipt_redaction": 1})
				} else if choice.Oversized {
					writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"detail": "queue payload exceeds agent response limit; job remains queued; update agent"})
				} else {
					writeJSON(w, http.StatusOK, map[string]any{"runtime_settings": s.idleExecutorSettingsLocked(r)})
				}
				return
			}
			// The first compatible job gets one durable lease. Oversized jobs
			// retain their IDs, arguments and ordering for a later reader update.
			job := s.shellJobs[choice.ID]
			if !s.localShellDeliveryFencedLocked(job) {
				if err := s.verifyOwnerDispatch(r.Context()); err != nil {
					writeJSON(w, http.StatusServiceUnavailable, unavailableExecutorQueue(err.Error()))
					return
				}
			}
			if fallbackOrigin != "" && s.localExecutors["shell:"+name] != nil && tokenMatches(r, s.localExecutorTokens["shell:"+name]) {
				if s.memberPollRemoteNext == nil {
					s.memberPollRemoteNext = make(map[string]bool)
				}
				s.memberPollRemoteNext[name] = true
			}
			if job.RequestKey != "" && r.URL.Query().Get("durable_accept") == "1" {
				if !s.offerAuditReadyLocked(w, job) {
					return
				}
				writeShellQueueEnvelope(w, choice.Payload)
				return
			}
			if s.commitShellQueueDispatchLocked(w, job) {
				s.forwardVaultUseLocked(r, job)
				s.shellQueues[name] = choice.Queue
				s.protectIssuedShellLocked(r, job)
				writeShellQueueEnvelope(w, choice.Payload)
			}
			return
		}
		if origin := s.memberQuorumHubs.Current(); origin != "" && !(s.ordered != nil && s.ordered.coordinator()) && s.localExecutors["shell:"+name] != nil && tokenMatches(r, s.localExecutorTokens["shell:"+name]) {
			// proxyMemberRequest can panic ErrAbortHandler when the peer
			// disconnects mid-poll. Release the mutex only around the proxy
			// call and restore it even on panic, so the deferred unlock at
			// the top of pollShellQueue never fires twice.
			s.mu.Unlock()
			func() {
				defer func() {
					if recover() != nil {
						s.mu.Lock()
					}
				}()
				s.proxyMemberRequest(w, r, origin, true)
				s.mu.Lock()
			}()
			return
		}
		remaining := time.Until(deadline)
		if s.drainingPolls && s.memberParkedPolls[name] == nil && s.localExecutors["shell:"+name] != nil &&
			(embedded || tokenMatches(r, s.localExecutorTokens["shell:"+name])) {
			// An update counts the idle poll of its own executor as work and
			// refuses new calls meanwhile: do not let it wait a full long poll.
			// A cancelled task or pending work still gets this last second.
			remaining = min(remaining, time.Until(pollStarted.Add(time.Second)))
			if remaining <= 0 {
				writeJSON(w, http.StatusOK, map[string]any{"runtime_settings": s.idleExecutorSettingsLocked(r)})
				return
			}
		}
		// The role can change while this poll waits on its local queue. A
		// newly elected coordinator must not use the former writer snapshot.
		if remaining <= 0 && fallbackOrigin != "" && !(s.ordered != nil && s.ordered.coordinator()) && s.localExecutors["shell:"+name] != nil && tokenMatches(r, s.localExecutorTokens["shell:"+name]) {
			// The local queue stayed empty for the whole local window: wait at
			// the writer's member queue too, where remotely submitted work for
			// this executor is queued. Local work still ends this wait.
			s.parkPollLocked(r, name, fallbackOrigin, remoteSeconds)
			waitCond(s.cond, time.Second)
			continue
		}
		if remaining <= 0 {
			// A successful idle poll can otherwise pin a standalone client to
			// the fallback reader long after the writer has returned.
			if !embedded && s.localExecutors["shell:"+name] == nil {
				s.markIdleQueueRouteLocked(w, r)
			}
			writeJSON(w, http.StatusOK, map[string]any{"runtime_settings": s.idleExecutorSettingsLocked(r)})
			return
		}
		waitCond(s.cond, minDuration(remaining, time.Second))
	}
}

func (s *Server) touchShellPollLocked(name string, r *http.Request) bool {
	if name == "" {
		return false
	}
	now := nowFloat()
	agentID := "shell:" + name
	if agent := s.agents[agentID]; agent != nil && agent.Status == "disabled" {
		return false
	}
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	if mode == "" {
		mode = "long_poll"
	}
	meta := map[string]any{
		"mode":                  mode,
		"transport_role":        firstNonEmpty(r.URL.Query().Get("transport_role"), "shellmcp_transport_layer"),
		"backend":               firstNonEmpty(r.URL.Query().Get("backend"), "local"),
		"poll_heartbeat":        true,
		"heartbeat_best_effort": true,
	}
	for _, key := range []string{"server_id", "public_key", "fingerprint", "hostname", "base_url", "os", "arch", "git_commit", "default_user", "default_home", "default_cwd", "self_repair_state"} {
		if v := strings.TrimSpace(r.URL.Query().Get(key)); v != "" {
			meta[key] = v
		}
	}
	// Capability absence on a fresh authenticated poll must clear a previous
	// announcement, including an executor rollback to an older binary.
	meta["file_transfer_version"] = intFromString(r.URL.Query().Get("file_transfer_version"))
	meta["slot_choices"] = r.URL.Query().Get("slot_choices")
	if s.localExecutors[agentID] != nil && s.fileShareExecutor != nil {
		meta["file_stream_version"] = 1
	}
	for _, key := range []string{"cores", "mem_mb", "build_version", "filesystem_acl_version", "spool_bytes", "storage_bytes", "outbox_depth", "outbox_retry_attempts", "queue_poll_count", "queue_poll_errors", "queue_poll_latency_ms", "outbox_retry_failures", "outbox_delivered", "self_repair_desired"} {
		if v := intFromString(r.URL.Query().Get(key)); v > 0 {
			meta[key] = v
		}
	}
	identity := shellIdentityFromMap(meta)
	if !s.localExecutorMatchesLocked(agentID, identity) {
		return false
	}
	approved := s.shellIdentityApprovedLocked(agentID, identity)
	if s.agents[agentID] == nil && r.Context().Value(memberExecutorKey{}) == agentID {
		approved = true // the member queue verified the owner-enrolled ID, key and fingerprint
	}
	// An empty identity beat reads as pre-approved for legacy agents. A
	// self-enrolled agent must stay unapproved until an admin explicitly
	// approves it, regardless of what the poll discloses about itself.
	if approved {
		if a := s.agents[agentID]; a != nil {
			if truthyAny(a.Meta["self_enrolled"]) && !truthyAny(a.Meta["approved"]) {
				approved = false
			}
		}
	}
	if !approved && s.cfg.StandaloneAutoTrust && r != nil && r.Header.Get(globalShellAuthHeader) == "1" {
		// Single-computer install: the agent presenting the Hub's own shell
		// credential was installed alongside this Hub by the same person; no
		// pending-approval round-trip is meaningful there. Fleet Hubs never
		// set StandaloneAutoTrust and keep the approval gate.
		approved = true
		meta["local_install"] = true
	}
	meta["approved"] = approved
	if a := s.agents[agentID]; a != nil {
		previousStatus := a.Status
		var previousIdentity map[string]any
		if !approved || a.Meta["identity_unknown"] != nil {
			previousIdentity = shellIdentityView(a.Meta)
		}
		var recordedIdentity map[string]any
		if a.Meta["identity_unknown"] != nil {
			recordedIdentity = cloneMap(a.Meta)
		}
		if !approved {
			a.Status = "awaiting_approval"
			a.LastSeen = now
		} else {
			s.markAgentOnlineLocked(a, now)
		}
		a.Transport = mode
		if a.Meta == nil {
			a.Meta = map[string]any{}
		}
		for k, v := range meta {
			a.Meta[k] = v
		}
		if recordedIdentity != nil {
			syncShellIdentityRecord(a.Meta, recordedIdentity)
		}
		if a.Status != previousStatus || previousIdentity != nil && !maps.Equal(previousIdentity, shellIdentityView(a.Meta)) {
			// A transition (e.g. standalone auto-trust flipping an awaiting
			// agent online) must reach disk; otherwise the restored registry
			// state contradicts the live one until the next unrelated save.
			if err := s.saveObservedRegistryLocked(); err != nil {
				log.Printf("registry state save failed: %v", err)
			}
		}
		return approved
	}
	status := "online"
	auditName := "queue_poll_register"
	if !approved {
		status = "awaiting_approval"
		auditName = "queue_poll_awaiting_approval"
	}
	enrollToken := ""
	if r != nil {
		enrollToken = r.Header.Get(selfEnrollTokenHeader)
	}
	if enrollToken != "" && s.agents[agentID] == nil {
		// A self-enrolled credential binds to this agent immediately: the
		// same bearer authenticates every later poll and result post. The
		// agent stays awaiting_approval — even with an empty identity beat,
		// which would otherwise read as pre-approved — until an admin
		// approves it.
		approved = false
		meta["approved"] = false
		meta["self_enrolled"] = true
		meta[shellTokenHashMetaKey] = shellTokenHash(enrollToken)
		if s.localExecutorTokens == nil {
			s.localExecutorTokens = map[string]string{}
		}
		s.localExecutorTokens[agentID] = enrollToken
		status = "awaiting_approval"
		auditName = "queue_poll_awaiting_approval"
	}
	newAgent := &Agent{AgentID: agentID, Name: "Shell: " + name, Kind: "virtual_shell", Transport: mode, Status: status, LastSeen: now, Capabilities: []string{"shell", "system", "tasks", "logs"}, Meta: meta}
	s.prepareAgentLocked(newAgent)
	s.agents[agentID] = newAgent
	s.addAuditLocked(auditName, map[string]any{"agent_id": agentID, "transport": mode, "self_enrolled": enrollToken != ""})
	if err := s.saveObservedRegistryLocked(); err != nil {
		log.Printf("registry state save failed: %v", err)
	}
	if err := s.saveFailoverStateBundleLocked(); err != nil {
		log.Printf("failover state save failed: %v", err)
	}
	return approved
}

func shellIdentityFromMap(values map[string]any) map[string]string {
	identity := map[string]string{}
	for _, key := range []string{"server_id", "public_key", "fingerprint"} {
		if value := strings.TrimSpace(fmt.Sprint(values[key])); value != "" && value != "<nil>" {
			identity[key] = value
		}
	}
	return identity
}

func (s *Server) shellIdentityApprovedLocked(agentID string, identity map[string]string) bool {
	if len(identity) == 0 {
		return true
	}
	agent := s.agents[agentID]
	if agent == nil {
		return false
	}
	for key, expected := range identity {
		actual := strings.TrimSpace(fmt.Sprint(agent.Meta[key]))
		if actual != "" && actual != "<nil>" && actual != expected {
			return false
		}
	}
	if approved, ok := agent.Meta["approved"].(bool); ok {
		return approved
	}
	return true
}

func (s *Server) shellQueueResult(w http.ResponseWriter, r *http.Request, name string) {
	var res struct {
		SealedOutput []byte         `json:"sealed_output"`
		Process      *launchProcess `json:"process,omitempty"`
		ID           string         `json:"id"`
		Result       any            `json:"result"`
		ChildRef     string         `json:"child_ref"`
		ChildTool    string         `json:"child_tool"`
		Scope        string         `json:"scope"`
		Profile      string         `json:"profile"`
		Error        any            `json:"error"`

		Partial *partialwire.Batch `json:"partial"`
	}
	if err := readJSON(r, &res); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	owner, scoped, handleErr := decodeOwnerHandle(res.ID)
	if handleErr != nil || scoped && owner.Kind != "task" || r.URL.Query().Has("job_id") && r.URL.Query().Get("job_id") != res.ID {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "receipt does not match routed task"})
		return
	}
	if scoped && owner.OwnerID != s.localReadbackOwnerID() {
		receiptUnavailable(w)
		return
	}
	ack := map[string]any{"ok": true}
	if scoped {
		ack["id"], ack["owner_id"] = res.ID, owner.OwnerID
	}
	s.mu.Lock()
	if err := s.refreshTaskRecordsLocked(res.ID); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
		return
	}
	job := s.shellJobs[res.ID]
	if job == nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
		return
	}
	if job.Server != canonicalShellQueueName(name) {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "job belongs to another executor"})
		return
	}
	if !s.executorOwnsReceiptLocked(r, job.Server) || !s.localShellReceiptMatchesLocked(r, job) {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "executor credential does not own job"})
		return
	}
	if (job.originalPush || job.quorumPendingUnmaterialized && job.sequenceAdmissionSelector != "") && job.Status == "queued" {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "original has no dispatch lease"})
		return
	}
	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/child-task-resume") {
		defer s.mu.Unlock()
		if !scoped || job.Caller == nil || job.Caller.ProfileID == "" || job.Caller.ProfileID != res.Profile ||
			job.ToolName != "mcp_call" || res.ChildRef == "" || res.ChildRef != firstString(job.Arguments, "ref") ||
			res.ChildTool == "" || res.ChildTool != firstString(job.Arguments, "name") ||
			len(res.Scope) != 64 || res.Scope != firstString(job.Arguments, "_connection_scope") ||
			job.ReceiptTarget != "mcp:shell:"+job.Server+":"+res.ChildRef ||
			res.Result != nil || res.Error != nil || res.Process != nil || res.SealedOutput != nil {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "child Tasks continuation does not match the original Job"})
			return
		}
		ack["terminal"] = job.Status == "completed" || job.Status == "failed" || job.Status == "cancelled"
		if job.Status != "running" && ack["terminal"] != true {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "original Job was not dispatched"})
			return
		}
		writeJSON(w, http.StatusOK, ack)
		return
	}
	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/reject-invalid-env") {
		defer s.mu.Unlock()
		if job.RequestKey == "" || res.Result != nil || res.Error != nil || res.Process != nil || len(res.SealedOutput) != 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid refusal"})
			return
		}
		if job.Status == "failed" && firstString(mapValue(job.Error), "code") == invalidQueueEnvReason {
			writeJSON(w, http.StatusOK, ack)
			return
		}
		if !verifiedMalformedShellQueueEnvironment(job) {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "malformed environment refusal not verified"})
			return
		}
		if !s.localShellDeliveryFencedLocked(job) {
			if err := s.verifyOwnerDispatch(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, unavailableExecutorQueue(err.Error()))
				return
			}
		}
		if err := s.refuseMalformedShellQueueEnvironmentLocked(job); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "refusal persistence failed"})
			return
		}
		s.shellQueues[name] = slices.DeleteFunc(s.shellQueues[name], func(id string) bool { return id == job.ID })
		writeJSON(w, http.StatusOK, ack)
		return
	}
	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/reject") {
		defer s.mu.Unlock()
		if job.RequestKey == "" || res.Result != nil || res.Error != nil || res.Process != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid refusal"})
			return
		}
		if job.Status == "queued" {
			if !s.localShellDeliveryFencedLocked(job) {
				if err := s.verifyOwnerDispatch(r.Context()); err != nil {
					writeJSON(w, http.StatusServiceUnavailable, unavailableExecutorQueue(err.Error()))
					return
				}
			}
			change := s.beginTaskMutationLocked(job.ID)
			job.Status = "failed"
			job.DoneAt = nowFloat()
			job.Error = map[string]any{"code": "durable_offer_too_large", "message": oversizedOfferText(job, s.shellRuntimeSettingsLocked()), "executed": false}
			job.ClientHistory = false // Refused before the executor accepted the offer.
			s.finishTaskRecordsLocked(job.ID, job.Status, job.Error)
			if err := change.commit(); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "refusal persistence failed"})
				return
			}
			s.shellQueues[name] = slices.DeleteFunc(s.shellQueues[name], func(id string) bool { return id == job.ID })
			s.cond.Broadcast()
		} else if job.Status != "failed" || firstString(mapValue(job.Error), "code") != "durable_offer_too_large" {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "task already accepted"})
			return
		}
		writeJSON(w, http.StatusOK, ack)
		return
	}
	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/accept") {
		defer s.mu.Unlock()
		if job.RequestKey == "" || res.Result != nil || res.Error != nil || res.Process != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid acceptance"})
			return
		}
		if job.Status == "queued" {
			if !s.localShellDeliveryFencedLocked(job) {
				if err := s.verifyOwnerDispatch(r.Context()); err != nil {
					writeJSON(w, http.StatusServiceUnavailable, unavailableExecutorQueue(err.Error()))
					return
				}
			}
			if !s.commitShellQueueDispatchLocked(w, job) {
				return
			}
			s.shellQueues[name] = slices.DeleteFunc(s.shellQueues[name], func(id string) bool { return id == job.ID })
			s.protectIssuedShellLocked(r, job)
		} else if job.Status != "running" && job.Status != "completed" && job.Status != "failed" && job.Status != "cancelled" {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "task unavailable"})
			return
		}
		for _, read := range s.historyReads {
			if read.name == name {
				read.busy = true
			}
		}
		ack["terminal"] = job.Status == "completed" || job.Status == "failed" || job.Status == "cancelled"
		writeJSON(w, http.StatusOK, ack)
		return
	}
	if scoped && job.StartedAt == 0 && job.Status == "queued" {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "receipt for a task that has not been dispatched"})
		return
	}
	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/progress") {
		defer s.mu.Unlock()
		if res.Partial != nil && res.Process == nil && res.Result == nil && res.Error == nil {
			s.keepPartialLocked(w, job, *res.Partial, ack)
			return
		}
		if !res.Process.valid() || res.Result != nil || res.Error != nil || res.SealedOutput != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid process start"})
			return
		}
		// Late or repeated starts never replace evidence or acknowledge cancellation.
		if job.Status == "running" && job.Caller != nil && job.Caller.Process == nil {
			change := s.beginTaskMutationLocked(job.ID)
			caller := *job.Caller
			caller.Process = res.Process
			job.Caller = &caller
			if err := change.commit(); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "process start persistence failed"})
				return
			}
		}
		writeJSON(w, http.StatusOK, ack)
		return
	}
	if job.Status == "cancelled" {
		if err := s.acknowledgeTaskControlLocked(job.Server, job.ID); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "cancellation acknowledgement failed; retry"})
			return
		}
		s.mu.Unlock()
		ack["cancelled"] = true
		writeJSON(w, http.StatusOK, ack)
		return
	}
	// A lost HTTP acknowledgment can make the outbox send the same result
	// to a successor. Preserve the first committed executor receipt. A late
	// real result may still resolve the Hub's synthetic orphan timeout.
	if job.Status == "completed" || (job.Status == "failed" && firstString(mapValue(job.Error), "code") != "orphaned_running_task") {
		copy := s.terminalCopyLocked(job)
		offline := job.offlineShell
		s.mu.Unlock()
		ack["already_recorded"] = true
		s.finishReceiptCopy(w, r, ack, copy, offline)
		return
	}
	// The previous worker version returns raw output to its original issuer.
	// Recover the issuer-local dictionary after a restart before accepting a
	// byte for persistence, readback or a terminal copy.
	secrets, err := s.originalReceiptSecrets(job)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "original redaction key unavailable; retain executor receipt"})
		return
	}
	if res.SealedOutput != nil {
		if res.Result != nil || res.Error != nil || (job.ToolName != "" && job.ToolName != "shell_exec") {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid protected receipt"})
			return
		}
		var streams map[string][]byte
		if job.ClientHistory {
			streams = make(map[string][]byte)
		}
		res.Result, err = s.openReceiptOutput(job.ID, res.SealedOutput, secrets, streams)
		if err != nil {
			s.mu.Unlock()
			receiptUnavailable(w)
			return
		}
	} else if res.Result != nil {
		res.Result = s.maskOutput(nil, res.Result, true)
	}
	if res.Error != nil {
		res.Error = s.maskOutput(nil, res.Error, true)
	}
	if len(secrets) > 0 {
		res.Result = receiptredaction.SanitizedResult(res.Result, secrets)
		res.Error = redactSecretValues(res.Error, secrets)
	}
	change := s.beginTaskMutationLocked(job.ID)
	if p := res.Process; p.valid() && job.Caller != nil && job.Caller.Process == nil {
		caller := *job.Caller
		caller.Process = p
		job.Caller = &caller
	}
	s.partials.forget(job.ID)
	job.DoneAt = nowFloat()
	job.Status = "completed"
	job.Result = res.Result
	job.Error = res.Error
	if res.Error != nil {
		job.Status = "failed"
	}
	// A receipt that shares the task id follows the dispatch job into its
	// terminal state, so no record of this task stays unfinished.
	s.finishTaskRecordsLocked(job.ID, job.Status, job.Error)
	fields := launcherSummary(job.Caller)
	fields["server"], fields["job_id"], fields["status"] = name, res.ID, job.Status
	if job.TraceID != "" {
		fields["trace_id"] = job.TraceID
	}
	if job.TraceParent != "" {
		fields["traceparent"] = job.TraceParent
	}
	s.addAuditLocked("shell_result", fields)
	if err := change.commit(); err != nil {
		log.Printf("task result commit failed: %v", err)
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task result persistence failed; retry delivery"})
		return
	}
	s.forwardVaultUseLocked(r, job)
	copy := s.terminalCopyLocked(job)
	offline := job.offlineShell
	s.cond.Broadcast()
	s.mu.Unlock()
	s.finishReceiptCopy(w, r, ack, copy, offline)
}

func (s *Server) mcpRelayRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	agentID := firstString(req, "agent_id", "id")
	if agentID == "" {
		agentID = firstString(req, "name")
	}
	if agentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing agent_id"})
		return
	}
	name := firstString(req, "name")
	if name == "" {
		name = agentID
	}
	kind := firstString(req, "kind")
	if kind == "" {
		kind = "real_mcp"
	}
	transport := firstString(req, "transport")
	if transport == "" {
		transport = "stdio"
	}
	caps := stringSlice(req["capabilities"])
	meta := mapValue(req["meta"])
	// The human label is first class: renaming a machine changes the label,
	// never the registry identity (agent_id and fingerprint).
	label := firstString(req, "label")
	if label == "" {
		label = firstString(meta, "label")
	}
	credential := relayCredential(r)
	legacyCredential := s.legacyRelayCredentialAllowed(credential)
	enrollment := s.relayEnrollmentAllowed(credential)
	publicKey := firstString(req, "public_key")
	fingerprint := firstString(req, "fingerprint")
	signature := firstString(req, "signature")
	var issuedCredential string
	s.mu.Lock()
	boundCredential := s.relayCredentialAllowedLocked(agentID, credential)
	existing := s.agents[agentID]
	if legacyCredential || boundCredential {
		newAgent := &Agent{AgentID: agentID, Name: name, Label: label, Kind: kind, Transport: transport, Status: "online", LastSeen: nowFloat(), Capabilities: caps, Meta: meta}
		s.prepareAgentLocked(newAgent)
		s.agents[agentID] = newAgent
		credentialMode := "agent"
		if legacyCredential {
			credentialMode = "legacy"
		}
		s.addAuditLocked("mcp_register", map[string]any{"agent_id": agentID, "kind": kind, "transport": transport, "credential_mode": credentialMode})
		if err := s.saveRegistryStateLocked(); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "registry persistence failed"})
			return
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": agentID, "status": "registered"})
		return
	}
	if enrollment {
		if publicKey == "" || fingerprint == "" || !relayFingerprintMatches(publicKey, fingerprint) || existing != nil || s.relayEnrollments[agentID].AgentID != "" {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "agent_id is already enrolled or identity is missing"})
			return
		}
		challenge, err := newRelayCredential()
		if err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "enrollment challenge generation failed"})
			return
		}
		candidate := &Agent{AgentID: agentID, Name: name, Label: label, Kind: kind, Transport: transport, Status: "awaiting_approval", LastSeen: nowFloat(), Capabilities: caps, Meta: meta}
		s.prepareAgentLocked(candidate)
		candidate.Meta["public_key"] = publicKey
		candidate.Meta["fingerprint"] = fingerprint
		candidate.Meta["approved"] = false
		s.agents[agentID] = candidate
		s.relayEnrollments[agentID] = relayEnrollment{AgentID: agentID, PublicKey: publicKey, Fingerprint: fingerprint, Challenge: challenge}
		if err := s.saveRegistryStateLocked(); err != nil {
			delete(s.agents, agentID)
			delete(s.relayEnrollments, agentID)
			s.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "registry persistence failed"})
			return
		}
		s.addAuditLocked("mcp_enrollment_pending", map[string]any{"agent_id": agentID, "fingerprint": fingerprint})
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": agentID, "status": "awaiting_approval", "challenge": challenge})
		return
	}
	candidate, pending := s.relayEnrollments[agentID]
	if !pending || publicKey != candidate.PublicKey || fingerprint != candidate.Fingerprint || !verifyRelayEnrollment(agentID, candidate, signature) {
		s.mu.Unlock()
		writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
		return
	}
	if existing == nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "pending enrollment agent is missing"})
		return
	}
	if existing.Meta == nil {
		existing.Meta = map[string]any{}
	}
	if existing.Meta["approved"] != true && s.cfg.DebugLowSecurity {
		existing.Meta["approved"] = true
		s.addAuditLocked("debug_autoapprove_signed_relay_enrollment", map[string]any{"agent_id": agentID, "fingerprint": fingerprint})
	}
	if existing.Meta["approved"] != true {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": agentID, "status": "awaiting_approval"})
		return
	}
	var err error
	issuedCredential, err = newRelayCredential()
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "relay credential generation failed"})
		return
	}
	s.relayCredentials[agentID] = relayCredentialDigest(issuedCredential)
	delete(s.relayEnrollments, agentID)
	s.markAgentOnlineLocked(existing, nowFloat())
	s.addAuditLocked("mcp_enrollment_approved", map[string]any{"agent_id": agentID, "fingerprint": fingerprint})
	if err := s.saveRegistryStateLocked(); err != nil {
		delete(s.relayCredentials, agentID)
		s.relayEnrollments[agentID] = candidate
		existing.Status = "awaiting_approval"
		existing.Meta["approved"] = true
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "registry persistence failed"})
		return
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": agentID, "status": "registered", "relay_token": issuedCredential})
}

func (s *Server) mcpRelayPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	agentID, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/mcp-relay/poll/"))
	agentID = strings.Trim(agentID, "/")
	if agentID == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "missing agent"})
		return
	}
	credential := relayCredential(r)
	if !s.legacyRelayCredentialAllowed(credential) {
		s.mu.Lock()
		allowed := s.relayCredentialAllowedLocked(agentID, credential)
		s.mu.Unlock()
		if !allowed {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
			return
		}
	}
	// The relay credential is verified; release before an empty queue waits.
	releaseAuthAdmission(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	timeout := boundedQueryDuration(r, "timeout", s.shellQueuePollMaxLocked())
	deadline := time.Now().Add(timeout)
	for {
		if s.stoppingPolls {
			writeJSON(w, http.StatusOK, map[string]any{})
			return
		}
		if err := s.recoverPendingRelayLocked(r.Context(), agentID); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "queued relay recovery unavailable; retry"})
			return
		}
		if a := s.agents[agentID]; a != nil {
			s.markAgentOnlineLocked(a, nowFloat())
		}
		if q := s.relayQueues[agentID]; len(q) > 0 {
			if err := s.verifyOwnerDispatch(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, unavailableExecutorQueue(err.Error()))
				return
			}
			id := q[0]
			if err := s.refreshTaskRecordsLocked(id); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
				return
			}
			s.relayQueues[agentID] = q[1:]
			job := s.relayJobs[id]
			if job == nil || job.Status != "queued" || job.StartedAt != 0 || job.pendingUnmaterialized {
				continue
			}
			if expired, err := s.expireQueuedRequestLocked(id, job.CreatedAt); err != nil {
				s.relayQueues[agentID] = append([]string{id}, s.relayQueues[agentID]...)
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task expiration persistence unavailable; retry"})
				return
			} else if expired {
				continue
			}
			previousStatus, previousStarted := job.Status, job.StartedAt
			job.Status = "running"
			job.StartedAt = nowFloat()
			if err := s.saveTaskStateLocked(job.ID); err != nil {
				log.Printf("task dispatch commit failed: %v", err)
				job.Status, job.StartedAt = previousStatus, previousStarted
				s.relayQueues[agentID] = append([]string{id}, s.relayQueues[agentID]...)
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task dispatch persistence failed; retry polling"})
				return
			}
			payload := map[string]any{"id": job.ID, "method": job.Method, "params": job.Params}
			if _, key, ok := strings.Cut(job.RequestKey, ":"); ok && key != "" && job.Method == "tools/call" && !strings.HasPrefix(job.RequestKey, operationwire.Prefix) {
				payload["idempotency_key"] = key
				payload["operation_id"] = sha256Hex([]byte(job.RequestKey))
			}
			if job.TraceID != "" {
				payload["trace_id"] = job.TraceID
			}
			if job.TraceParent != "" {
				payload["traceparent"] = job.TraceParent
			}
			writeJSON(w, http.StatusOK, payload)
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			writeJSON(w, http.StatusOK, map[string]any{})
			return
		}
		waitCond(s.cond, minDuration(remaining, time.Second))
	}
}

func (s *Server) mcpRelayResult(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	agentID, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/mcp-relay/result/"))
	agentID = strings.Trim(agentID, "/")
	credential := relayCredential(r)
	if !s.legacyRelayCredentialAllowed(credential) {
		s.mu.Lock()
		allowed := s.relayCredentialAllowedLocked(agentID, credential)
		s.mu.Unlock()
		if !allowed {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "unauthorized"})
			return
		}
	}
	var res struct {
		ID     string         `json:"id"`
		OK     *bool          `json:"ok"`
		Result map[string]any `json:"result"`
		Error  any            `json:"error"`
	}
	if err := readJSON(r, &res); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	s.mu.Lock()
	if err := s.refreshTaskRecordsLocked(res.ID); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
		return
	}
	job := s.relayJobs[res.ID]
	if job == nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
		return
	}
	if job.AgentID != agentID {
		s.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "relay result does not belong to this agent"})
		return
	}
	if job.Status == "completed" || job.Status == "failed" || job.Status == "cancelled" {
		s.mu.Unlock()
		if job.Status == "cancelled" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": true})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "relay job already has a terminal result"})
		return
	}
	change := s.beginTaskMutationLocked(job.ID)
	job.DoneAt = nowFloat()
	job.Result = mapValue(s.maskOutput(nil, res.Result, true))
	if res.OK != nil && !*res.OK {
		job.Status = "failed"
		job.Error = s.maskOutput(nil, res.Error, true)
	} else {
		job.Status = "completed"
	}
	// A dispatch job that shares the task id follows the receipt into its
	// terminal state, so no record of this task stays unfinished.
	s.finishTaskRecordsLocked(job.ID, job.Status, job.Error)
	for _, entry := range s.idempotency {
		if entry.JobID == job.ID {
			entry.Response = cloneMap(relayJobResponse(job))
		}
	}
	fields := map[string]any{"server_id": agentID, "job_id": res.ID, "status": job.Status}
	if job.TraceID != "" {
		fields["trace_id"] = job.TraceID
	}
	if job.TraceParent != "" {
		fields["traceparent"] = job.TraceParent
	}
	s.addAuditLocked("mcp_result", fields)
	if err := change.commit(); err != nil {
		log.Printf("task result commit failed: %v", err)
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task result persistence failed; retry delivery"})
		return
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) mcpRelayServers(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	servers := s.publicServersLockedWithDetail(r, true)
	s.mu.Unlock()
	query := strings.ToLower(r.URL.Query().Get("query"))
	status := r.URL.Query().Get("status")
	filtered := make([]map[string]any, 0, len(servers))
	for _, server := range servers {
		if status != "" && firstString(server, "status") != status {
			continue
		}
		if !discoveryRowMatchesQuery(server, query) {
			continue
		}
		filtered = append(filtered, server)
	}
	args := map[string]any{"query": query, "status": status, "detail": r.URL.Query().Get("detail")}
	writeJSON(w, http.StatusOK, s.presentTokenOutput(r, "discover", args, map[string]any{"servers": filtered}))
}

// mcpRelayAgents is a deprecated compatibility alias for old clients.
func (s *Server) mcpRelayAgents(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	agents := s.publicAgentsLocked(r)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (s *Server) publicServersLocked(r *http.Request) []map[string]any {
	return s.publicServersLockedWithDetail(r, false)
}

func (s *Server) publicServersLockedWithDetail(r *http.Request, detail bool) []map[string]any {
	agents := s.publicAgentsLocked(r)
	servers := make([]map[string]any, 0, len(agents))
	for _, a := range agents {
		if r != nil && (!profileAllowsTarget(r, a.AgentID) || !agentOwnerProfileAllowed(r, a)) {
			continue
		}
		server := agentAsServer(a)
		if hostname := firstString(a.Meta, "hostname"); hostname != "" && strings.HasPrefix(a.AgentID, "shell:") {
			server["name"] = hostname
		}
		if !detail {
			server = compactServer(server)
		}
		servers = append(servers, server)
	}
	return servers
}

func compactServer(server map[string]any) map[string]any {
	out := map[string]any{
		"server_id": server["server_id"],
		"name":      server["name"],
		"kind":      server["kind"],
		"status":    server["status"],
	}
	if paired, _ := server["paired"].(bool); paired {
		out["paired"] = true
	}
	return out
}

func fullDetailRequested(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "full") || truthyString(v)
	default:
		return false
	}
}

func agentAsServer(a Agent) map[string]any {
	server := map[string]any{
		"server_id":    a.AgentID,
		"name":         a.Name,
		"kind":         a.Kind,
		"transport":    a.Transport,
		"status":       a.Status,
		"last_seen":    a.LastSeen,
		"capabilities": a.Capabilities,
		"meta":         redactPublicMetadata(a.Meta),
	}
	if a.Label != "" {
		server["label"] = a.Label
	}
	if firstString(a.Meta, "backing_server_id") != "" {
		// A paired surface (control:, file:) is a surface of another server.
		server["paired"] = true
	}
	return server
}

// redactPublicMetadata removes credentials from agent metadata before it is
// returned by discovery. Agent transport arguments are operator-supplied and
// can contain authorization headers even when their enclosing key is benign.
func redactPublicMetadata(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		redacted := make(map[string]any, len(typed))
		for key, nested := range typed {
			if isSensitiveMetadataKey(key) {
				redacted[key] = "<redacted>"
				continue
			}
			redacted[key] = redactPublicMetadata(nested)
		}
		return redacted
	case []any:
		redacted := make([]any, len(typed))
		for index, nested := range typed {
			redacted[index] = redactPublicMetadata(nested)
		}
		return redacted
	case string:
		if isSensitiveMetadataValue(typed) {
			return "<redacted>"
		}
	}
	return value
}

func isSensitiveMetadataKey(key string) bool {
	lower := strings.ToLower(key)
	if lower == "launch_path" {
		return true
	}
	for _, marker := range []string{"token", "secret", "password", "authorization", "credential", "bearer", "api_key"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isSensitiveMetadataValue(value string) bool {
	lower := strings.ToLower(value)
	if strings.Contains(lower, "authorization:") || strings.Contains(lower, "bearer ") {
		return true
	}
	for _, key := range []string{"token", "secret", "password", "api_key"} {
		if strings.Contains(lower, key+"=") {
			return true
		}
	}
	return false
}

// publicBindingCollidesLocked protects canonical physical targets and qualified
// child names even if an old persisted binding was created before they existed.
func (s *Server) publicBindingCollidesLocked(slug string) bool {
	want := compactSlug(slug)
	if want == "" {
		return true
	}
	for _, prefix := range []string{"shell-", "file-", "control-", "mcp-"} {
		if strings.HasPrefix(slug, prefix) {
			return true
		}
	}
	matches := func(id string) bool { return compactSlug(id) == want }
	if matches("hub") || matches("control:hub") {
		return true
	}
	checkParent := func(id string, meta map[string]any) bool {
		if matches(id) {
			return true
		}
		if !strings.HasPrefix(id, "shell:") {
			return false
		}
		host := strings.TrimPrefix(id, "shell:")
		if matches("file:"+host) || matches("control:"+host) {
			return true
		}
		for _, raw := range sliceValue(meta["mcp_agents"]) {
			ref := firstString(mapValue(raw), "ref")
			if ref != "" && (matches("mcp:"+id+":"+ref) || matches(agentSlug(id)+"-"+agentSlug(ref))) {
				return true
			}
		}
		return false
	}
	for id, agent := range s.agents {
		if agent != nil && checkParent(id, agent.Meta) {
			return true
		}
	}
	for id := range s.membershipRoutes {
		if checkParent(id, s.membershipRouteMeta[id]) {
			return true
		}
	}
	for _, agent := range append(s.virtualAgentsLocked(), s.browserMCPAliasesLocked()...) {
		if matches(agent.AgentID) || (isChildMCPAgent(agent) && matches(agentSlug(firstString(agent.Meta, "parent_server_id"))+"-"+agentSlug(firstString(agent.Meta, "child_ref")))) {
			return true
		}
	}
	return false
}

// Invalid or newly conflicting persisted aliases do not claim a canonical URL.
func (s *Server) validPublicBindingsLocked() map[string]any {
	out := map[string]any{}
	for slug, target := range mapValue(s.settings.Values["public_app_bindings"]) {
		if !s.publicBindingCollidesLocked(slug) {
			out[slug] = target
		}
	}
	return out
}

func (s *Server) publicAgentsLocked(r *http.Request) []Agent {
	agents := make([]Agent, 0, len(s.agents)+len(virtualMCPDefinitions)+1)
	hub := s.hubAgentLocked()
	agents = append(agents, s.withExposeMetaLocked(hub, r))
	agents = append(agents, s.withExposeMetaLocked(Agent{AgentID: "control:hub", Name: "Control: Hub", Kind: "virtual_control", Transport: "internal", Status: "online", Capabilities: []string{"hub_settings", "webhooks", "failover"}, Meta: map[string]any{"backing_server_id": "hub"}}, r))
	for _, virtual := range s.virtualAgentsLocked() {
		agents = append(agents, s.withExposeMetaLocked(virtual, r))
	}
	browserAliases := s.browserMCPAliasesLocked()
	for _, alias := range browserAliases {
		agents = append(agents, s.withExposeMetaLocked(alias, r))
	}
	parents := make([]Agent, 0, len(s.agents))
	for _, a := range s.agents {
		cp := *a
		// The unified node reports its embedded ShellMCP to the local Hub,
		// not to the writer's legacy registry. Use an authenticated, live
		// membership route only if it matches the old approved shell identity.
		// This is a presentation overlay, not a registry or permission write.
		recovered := false
		freshCatalog := false
		if cp.Kind == "virtual_shell" && (cp.Status == "stale" || cp.Status == "offline") &&
			truthy(cp.Meta["approved"]) {
			if route, ok := s.membershipRoutes[cp.AgentID]; ok && route.LocalID != "" &&
				route.LocalID == firstString(cp.Meta, "server_id") {
				cp.Status = "online"
				cp.LastSeen = nowFloat()
				cp.Meta = cloneMap(cp.Meta)
				cp.Meta["base_url"] = route.URL
				cp.Meta["membership_transport"] = "authenticated_node_lease"
				recovered = true
				freshCatalog = route.CatalogFresh
			}
		}
		// An old child catalog is never made fresh by shell liveness alone.
		// A complete independently authenticated membership catalog may
		// accompany the live lease and authorize a matching projection.
		if recovered && (!freshCatalog || firstString(cp.Meta, "membership_catalog_status") != "complete") {
			parents = append(parents, *a)
		} else {
			parents = append(parents, cp)
		}
		agents = append(agents, s.withExposeMetaLocked(cp, r))
		if strings.HasPrefix(cp.AgentID, "shell:") && supportsPairedFileTarget(cp) {
			fileAgent := fileAgentForShell(cp)
			agents = append(agents, s.withExposeMetaLocked(fileAgent, r))
		}
		if strings.HasPrefix(cp.AgentID, "shell:") {
			agents = append(agents, s.withExposeMetaLocked(controlAgentForShell(cp), r))
		}
	}
	// A new node can be explicitly enrolled with its executor identity even
	// when no legacy ShellMCP record exists. Project only a live membership
	// route with that owner-granted identity; never replace a pending or
	// previously approved registry entry, and never persist this projection.
	for id, route := range s.membershipRoutes {
		if !strings.HasPrefix(id, "shell:") || route.LocalID == "" || s.agents[id] != nil {
			continue
		}
		member := Agent{AgentID: id, Name: "Shell: " + strings.TrimPrefix(id, "shell:"),
			Kind: "virtual_shell", Transport: "node", Status: "online", LastSeen: nowFloat(),
			Capabilities: []string{"shell", "system", "tasks", "logs"},
			Meta:         map[string]any{"approved": true, "server_id": route.LocalID, "fingerprint": route.LocalFingerprint, "membership_transport": "authenticated_node_lease"}}
		for key, value := range s.membershipRouteMeta[id] {
			member.Meta[key] = value
		}
		agents = append(agents, s.withExposeMetaLocked(member, r))
		if route.CatalogFresh && firstString(member.Meta, "membership_catalog_status") == "complete" {
			parents = append(parents, member)
		}
		if supportsPairedFileTarget(member) {
			agents = append(agents, s.withExposeMetaLocked(fileAgentForShell(member), r))
		}
	}
	bindings := s.validPublicBindingsLocked()
	usedSlugs := map[string]bool{}
	for slug := range bindings {
		usedSlugs[slug] = true
	}
	for _, a := range agents {
		usedSlugs[exposedAgentSlug(a)] = true
	}
	for _, parent := range parents {
		if !strings.HasPrefix(parent.AgentID, "shell:") {
			continue
		}
		children := childMCPAgents(parent)
		for _, child := range children {
			if backingHiddenByBrowserAliases(child, browserAliases) {
				continue
			}
			slug := agentSlug(firstString(child.Meta, "child_ref"))
			if slug == "" {
				continue
			}
			// Advertised URLs identify the parent even before duplicates appear.
			slug = agentSlug(parent.AgentID) + "-" + slug
			for boundSlug, target := range bindings {
				if target == child.AgentID {
					slug = boundSlug
					break
				}
			}
			if usedSlugs[slug] && bindings[slug] != child.AgentID {
				continue
			}
			child.Meta["public_mcp_slug"] = slug
			usedSlugs[slug] = true
			agents = append(agents, s.withExposeMetaLocked(child, r))
		}
	}
	return agents
}

func childMCPAgents(parent Agent) []Agent {
	items := sliceValue(parent.Meta["mcp_agents"])
	children := make([]Agent, 0, len(items))
	for _, raw := range items {
		descriptor := mapValue(raw)
		ref := strings.TrimSpace(firstString(descriptor, "ref"))
		if ref == "" || !truthyAny(descriptor["enabled"]) {
			continue
		}
		name := firstString(descriptor, "name")
		if name == "" {
			name = ref
		}
		status := parent.Status
		childMeta := map[string]any{
			"parent_server_id":          parent.AgentID,
			"child_ref":                 ref,
			"enabled":                   true,
			"connection_mode":           firstString(descriptor, "connection_mode"),
			"owner_profile_id":          firstString(descriptor, "owner_profile_id"),
			"child_task_poll_only":      descriptor["child_task_poll_only"] == true,
			"connection_scopes_version": intFromAny(descriptor["connection_scopes_version"]),
			"connection_instance":       firstString(descriptor, "connection_instance"),
			"managed_stdio_owner":       truthy(descriptor["managed_stdio_owner"]),
			"managed_stdio_platform":    truthy(descriptor["managed_stdio_platform"]),
		}
		if health := mapValue(descriptor["health"]); len(health) > 0 {
			childMeta["health"] = health
			protocol := mapValue(health["protocol"])
			process := mapValue(health["process"])
			if protocol["state"] == "failed" || protocol["state"] == "auth_required" || process["state"] == "exited" {
				status = "failed"
			}
		}
		children = append(children, Agent{
			AgentID:      "mcp:" + parent.AgentID + ":" + ref,
			Name:         name,
			Kind:         "child_mcp",
			Transport:    firstString(descriptor, "transport"),
			Status:       status,
			LastSeen:     parent.LastSeen,
			Capabilities: []string{"tools/list", "tools/call"},
			Meta:         childMeta,
		})
	}
	sort.Slice(children, func(i, j int) bool { return children[i].AgentID < children[j].AgentID })
	return children
}

func isChildMCPAgent(agent Agent) bool {
	return agent.Kind == "child_mcp" && firstString(agent.Meta, "parent_server_id") != "" && firstString(agent.Meta, "child_ref") != ""
}

func exposedAgentSlug(agent Agent) string {
	if slug := firstString(agent.Meta, "public_mcp_slug"); slug != "" {
		return slug
	}
	if slug := agentSlug(agent.AgentID); slug != "" {
		return slug
	}
	return agentSlug(agent.Name)
}

func childMCPResponse(raw map[string]any) map[string]any {
	response := mapValue(raw["response"])
	current := mapValue(response["structuredContent"])
	for range 5 {
		if firstString(current, "ref") != "" || firstString(current, "name") != "" {
			return current
		}
		if structured := mapValue(current["structuredContent"]); len(structured) > 0 {
			current = structured
			continue
		}
		if result := mapValue(current["result"]); len(result) > 0 {
			current = result
			continue
		}
		break
	}
	return current
}

func childMCPTools(raw map[string]any) []map[string]any {
	child := childMCPResponse(raw)
	items := outputRows(child["tools"])
	tools := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if tool := mapValue(item); len(tool) > 0 {
			tools = append(tools, tool)
		}
	}
	return tools
}

func (s *Server) withExposeMetaLocked(a Agent, r *http.Request) Agent {
	slug := firstString(a.Meta, "public_mcp_slug")
	if slug == "" {
		slug = exposedAgentSlug(a)
	}
	if slug == "" {
		slug = agentSlug(a.Name)
	}
	if a.Meta == nil {
		a.Meta = map[string]any{}
	} else {
		cp := make(map[string]any, len(a.Meta)+6)
		for k, v := range a.Meta {
			cp[k] = v
		}
		a.Meta = cp
	}
	path := "/server/" + slug + "/mcp"
	a.Meta["exposed_by_default"] = true
	a.Meta["public_mcp_slug"] = slug
	a.Meta["public_mcp_path"] = path
	if r != nil {
		a.Meta["public_mcp_endpoint"] = s.origin(r) + path
	}
	a.Meta["public_mcp_auth"] = map[string]any{"bearer": true, "oauth": true}
	return a
}

func (s *Server) hubAgentLocked() Agent {
	agent := Agent{AgentID: "hub", Name: "Bez Hands Server", Kind: "hub", Transport: "internal", Status: "online", LastSeen: nowFloat(), Capabilities: []string{"registry", "pending_servers", "mcp_relay"}, Meta: map[string]any{"server_count": len(s.agents)}}
	if s.quorumNode != nil {
		agent.Meta["quorum_mode"] = s.quorumMode
		if s.quorumControlOnly() {
			agent.Capabilities = append(agent.Capabilities, quorumControlCapability)
		}
	}
	return agent
}

// selectMCPRelayTarget validates a target before it can create a relay job.
// The relay must never infer a target because that can route an operation to
// an unrelated server.
func (s *Server) selectMCPRelayTarget(target string) (string, int, string) {
	target = strings.TrimSpace(target)
	var aliasErr error
	target, aliasErr = s.canonicalPublicTarget(target)
	if aliasErr != nil {
		return "", http.StatusBadRequest, aliasErr.Error()
	}
	if target == "" || target == "default" {
		return "", http.StatusBadRequest, "Explicit MCP target is required. Call listMcpServers first and pass one returned server_id. There is no default target."
	}
	if target == "hub" {
		return target, http.StatusOK, ""
	}
	if target == "control:hub" {
		return target, http.StatusOK, ""
	}
	if strings.HasPrefix(target, "control:") {
		backing := "shell:" + strings.TrimPrefix(target, "control:")
		s.mu.Lock()
		_, exists := s.agents[backing]
		s.mu.Unlock()
		if exists {
			return target, http.StatusOK, ""
		}
		return "", http.StatusNotFound, fmt.Sprintf("unknown control server %s", strings.TrimPrefix(target, "control:"))
	}
	if strings.HasPrefix(target, "file:") {
		backing := "shell:" + strings.TrimPrefix(target, "file:")
		s.mu.Lock()
		agent, exists := s.agents[backing]
		supported := exists && agent != nil && supportsPairedFileTarget(*agent)
		s.mu.Unlock()
		if supported {
			return target, http.StatusOK, ""
		}
		return "", http.StatusNotFound, fmt.Sprintf("unknown file server %s", strings.TrimPrefix(target, "file:"))
	}

	s.mu.Lock()
	_, exists := s.agents[target]
	if !exists {
		exists = s.virtualMCP[target]
	}
	if !exists {
		_, exists = s.exposedAgentByIDLocked(target)
	}
	s.mu.Unlock()
	if exists {
		return target, http.StatusOK, ""
	}
	if strings.HasPrefix(target, "shell:") {
		return "", http.StatusNotFound, fmt.Sprintf("unknown shell server %s", strings.TrimPrefix(target, "shell:"))
	}
	return "", http.StatusNotFound, fmt.Sprintf("unknown MCP relay server %s", target)
}

func (s *Server) exposedAgentByIDLocked(target string) (Agent, bool) {
	for _, agent := range s.publicAgentsLocked(nil) {
		if agent.AgentID == target {
			return agent, true
		}
	}
	return Agent{}, false
}

func (s *Server) mcpRelayTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	_ = readJSON(r, &req)
	if err := s.authorizePublicFacade(r, "schema", req); err != nil {
		s.auditToolDecision(r, firstString(req, "target", "server_id", "agent_id"), "schema", req, "deny", err.Error(), nil, http.StatusForbidden)
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	releaseAuthAdmission(r)
	if err := s.normalizePublicTargetArgs(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	target := firstString(req, "target", "server_id", "agent_id")
	selectedTarget, status, detail := s.selectMCPRelayTarget(target)
	if status != http.StatusOK {
		writeJSON(w, status, map[string]any{"detail": detail})
		return
	}
	target = selectedTarget
	if target == "hub" {
		s.writeTokenSchema(w, r, req, withActionToolHints(s.withSchemaContractMetadata(map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": toolsForRequest(r, target, s.hubToolsForRequest(r))}}), target))
		return
	}
	if virtual, ok := virtualMCPDefinitions[target]; ok {
		s.writeTokenSchema(w, r, req, withActionToolHints(s.withSchemaContractMetadata(map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": s.virtualMCPToolsForRequest(r, virtual)}}), target))
		return
	}
	if strings.HasPrefix(target, "shell:") {
		s.writeTokenSchema(w, r, req, withActionToolHints(s.withSchemaContractMetadata(map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": toolsForRequest(r, target, shellTools())}}), target))
		return
	}
	if strings.HasPrefix(target, "file:") {
		s.writeTokenSchema(w, r, req, withActionToolHints(s.withSchemaContractMetadata(map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": toolsForRequest(r, target, s.fileToolsForTarget(target))}}), target))
		return
	}
	if strings.HasPrefix(target, "control:") {
		// Typed control is a built-in surface, not a polling relay owner.
		s.writeTokenSchema(w, r, req, withActionToolHints(s.withSchemaContractMetadata(map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": toolsForRequest(r, target, controlTools(target))}}), target))
		return
	}
	s.mu.Lock()
	child, isChild := s.exposedAgentByIDLocked(target)
	s.mu.Unlock()
	if isChild && isChildMCPAgent(child) {
		r = s.personalChildRequest(r, child)
		result, err := s.agentToolsListForRequest(r, child)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"server_id": target, "status": "failed", "error": err})
			return
		}
		s.writeTokenSchema(w, r, req, withActionToolHints(s.withSchemaContractMetadata(map[string]any{"server_id": target, "status": "completed", "response": result}), target))
		return
	}
	if requestAccessMode(r) == accessModeReadonly {
		s.writeTokenSchema(w, r, req, map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": []map[string]any{}}})
		return
	}
	jobID := s.enqueueRelayWithTraceParentForRequest(r, target, "tools/list", nil, requestTraceID(r), requestTraceParent(r))
	if failure := s.relayEnqueueFailure(jobID); failure != nil {
		writeJSON(w, http.StatusServiceUnavailable, failure)
		return
	}
	if truthy(req["background"]) {
		s.writeTokenSchema(w, r, req, map[string]any{"server_id": target, "status": "running", "background": true, "job_id": jobID})
		return
	}
	resp := s.withSchemaContractMetadata(s.waitRelay(jobID, timeoutFromReq(req, s.cfg.DefaultTimeout)))
	resp = withActionToolHints(resp, target)
	s.writeTokenSchema(w, r, req, resp)
}

func (s *Server) mcpRelayCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var originalBody bytes.Buffer
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(r.Body, &originalBody), r.Body}
	var req map[string]any
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	if err := validateToolOutputDetail(req["detail"]); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	hasReference := firstString(req, "ref") != ""
	var referenceErr error
	req, referenceErr = s.resolveExecutionReference(r, req)
	if referenceErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": referenceErr.Error()})
		return
	}
	controlPresent := firstString(req, "context") != "" || firstString(mapValue(req["_meta"]), instructionContextMeta) != ""
	r = requestWithInstructionContext(r, req)
	req = withoutInstructionContext(req)
	if hasReference || controlPresent {
		encodedRequest, _ := json.Marshal(req)
		originalBody.Reset()
		originalBody.Write(encodedRequest)
	}

	// Keep canonical calls byte-for-byte intact. The decoded request contains
	// float64 values, so re-marshalling it can corrupt opaque caller numbers.
	priorTargets := map[string]string{}
	for _, key := range []string{"target", "server_id", "agent_id"} {
		priorTargets[key], _ = req[key].(string)
	}
	if err := s.normalizePublicTargetArgs(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var rawFields map[string]json.RawMessage
	for key, prior := range priorTargets {
		canonical, ok := req[key].(string)
		if !ok || canonical == prior {
			continue
		}
		if rawFields == nil {
			if err := json.Unmarshal(originalBody.Bytes(), &rawFields); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
		}
		rawFields[key], _ = json.Marshal(canonical)
	}
	if rawFields != nil {
		// Only routing fields are replaced. RawMessage preserves all numeric
		// literals, including nested arguments; do not HTML-escape opaque data.
		var canonicalBody bytes.Buffer
		encoder := json.NewEncoder(&canonicalBody)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(rawFields); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		originalBody.Reset()
		originalBody.Write(canonicalBody.Bytes())
	}
	target := firstString(req, "target", "server_id", "agent_id")
	toolName := firstString(req, "tool", "tool_name", "name")
	args := mapValue(req["arguments"])
	if len(args) == 0 {
		args = mapValue(req["args"])
	}
	if len(args) == 0 && firstString(req, "args_json") != "" {
		var err error
		args, err = toolArgsFromJSON(firstString(req, "args_json"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
			return
		}
	}
	if len(args) == 0 {
		if rawQuery := firstString(req, "query"); rawQuery != "" && strings.HasPrefix(strings.TrimSpace(rawQuery), "{") {
			if parsed, err := toolArgsFromJSON(rawQuery); err == nil {
				args = parsed
			}
		}
	}
	if len(args) == 0 {
		args = toolArgsFromTopLevel(req)
	}
	if toolName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing tool_name"})
		return
	}
	if err := authorizeToolCall(r, target, toolName); err != nil {
		s.auditToolDecision(r, target, toolName, args, "deny", err.Error(), nil, http.StatusForbidden)
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	r = requestWithInstructionContext(r, req)
	if failure := s.requireInstructionContext(r, target, toolName); failure != nil {
		writeJSON(w, http.StatusPreconditionRequired, failure)
		return
	}
	if status := s.reserveInstallOwner(r, target, toolName, args); status != http.StatusOK {
		writeJSON(w, status, map[string]any{"detail": "personal MCP ownership reservation failed", "executed": false})
		return
	}
	if s.forwardNodePeerCall(w, r, target, originalBody.Bytes()) {
		return
	}
	selectedTarget, status, detail := s.selectMCPRelayTarget(target)
	if status != http.StatusOK {
		writeJSON(w, status, map[string]any{"detail": detail})
		return
	}
	target = selectedTarget
	if response, blocked := s.validateSchemaContract(r, target, req); blocked {
		writeJSON(w, http.StatusConflict, response)
		return
	}
	// /mcp-relay/call is a task-aware Actions facade. Do not hold its HTTP
	// request open for the tool's execution timeout: that makes in-flight calls
	// fragile across Hub handover. Short calls still complete inline; longer
	// calls return job_id/task_id and are read through the job endpoint.
	waitTimeout := s.cfg.ActionSyncWait
	resp, status := s.executeMCPTool(r, target, toolName, args, truthy(req["background"]), waitTimeout, firstString(req, "idempotency_key"))
	masked := s.maskOutput(r, s.presentTokenOutput(r, "execute", req, resp), false)
	if status == http.StatusOK {
		masked = secretMarkHintForPlain(toolName, masked)
	}
	writeJSON(w, status, masked)
}

const (
	idempotencyTTL     = 15 * time.Minute
	idempotencyMaxSize = 1024
	idempotencyKeyMax  = 200
)

func (s *Server) executeMCPTool(r *http.Request, target, toolName string, args map[string]any, background bool, timeout time.Duration, key string, permits ...*nodeSubmissionPermit) (map[string]any, int) {
	if r != nil && r.Header.Get("X-GPTAdmin-Offline-Target") != "" && (r.Header.Get("X-GPTAdmin-Offline-Target") != target || toolName != "shell_exec") {
		return map[string]any{"status": "failed", "error": "peer target mismatch", "executed": false}, http.StatusForbidden
	}
	if offlineShellMCP(r) {
		_, secretEnv := args["secret_env"]
		if toolName != "shell_exec" || secretEnv || !s.offlineShellTargetAllowed(r, target) {
			return map[string]any{"status": "failed", "error": "offline execution is limited to the authorized local shell_exec", "executed": false}, http.StatusForbidden
		}
	}
	if canonical, err := s.canonicalPublicTarget(target); err == nil {
		args = withChildOAuthRedirect(canonical, toolName, args, s.origin(r))
	}
	if err := authorizeToolAction(r, target, toolName, args); err != nil {
		var banErr *CodexCallerBanError
		if errors.As(err, &banErr) {
			s.auditToolDecision(r, target, toolName, args, "deny", banErr.Reason, nil, http.StatusForbidden)
		}
		return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
	}
	if target == "hub" || target == "control:hub" {
		if retired := retiredRootTool(toolName); retired != nil {
			return retired, http.StatusBadRequest
		}
	}
	if failure := s.requireInstructionContext(r, target, toolName); failure != nil {
		return failure, http.StatusPreconditionRequired
	}
	if strings.HasPrefix(target, "mcp:") {
		s.mu.Lock()
		child, _ := s.exposedAgentByIDLocked(target)
		s.mu.Unlock()
		r = s.personalChildRequest(r, child)
	}
	if err := s.authorizeMCPConnectionOwner(r, target, toolName, args); err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
	}
	// Drain admission boundary: new submissions are rejected before any
	// idempotency reservation or job creation; receipt reads stay available.
	releaseSubmission, admitted := s.beginPermittedNodeSubmission(target, toolName, permits...)
	if !admitted {
		return map[string]any{"detail": nodeDrainRetryDetail, "retryable": true, "executed": false, "owner_target": target}, http.StatusServiceUnavailable
	}
	defer releaseSubmission()
	callArgs, approvalID := approvalArguments(args)
	if schema, known := s.builtInInputSchemaForTarget(target, toolName); known {
		if issue := validateMCPToolArguments(schema, callArgs); issue != nil {
			status := http.StatusBadRequest
			if issue.Code == "invalid_tool_schema" {
				status = http.StatusBadGateway
			}
			return map[string]any{"status": "failed", "error": issue.metadata()}, status
		}
	}
	if response, blocked := s.approvalGate(r, target, toolName, callArgs, approvalID); blocked {
		s.auditToolDecision(r, target, toolName, callArgs, "deny", "approval required", response, http.StatusPreconditionRequired)
		return response, http.StatusPreconditionRequired
	}
	if response, blocked := s.boundedAutonomousGate(r, target, toolName, callArgs); blocked {
		s.auditToolDecision(r, target, toolName, callArgs, "deny", "bounded autonomous budget exhausted", response, http.StatusTooManyRequests)
		return response, http.StatusTooManyRequests
	}
	args = callArgs
	filesystemACL, err := s.toolFilesystemACL(r, target, toolName, args)
	if err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
	}
	if filesystemACL != nil {
		server := strings.TrimPrefix(strings.TrimPrefix(target, "file:"), "shell:")
		s.mu.Lock()
		capable := s.filesystemACLExecutorCapableLocked(server)
		if filesystemACL.Version == fullInspectionACLVersion {
			filesystemACL.ExecutorIdentity = s.inspectionExecutorIdentityLocked(canonicalShellQueueName(server), target)
		}
		s.mu.Unlock()
		if filesystemACL.Version == fullInspectionACLVersion && filesystemACL.ExecutorIdentity == "" {
			return map[string]any{"status": "failed", "error": "full inspection requires an approved pinned executor with filesystem_acl_version 2"}, http.StatusForbidden
		}
		if !capable {
			return map[string]any{"status": "failed", "error": "filesystem ACL requires an approved executor with filesystem_acl_version 1"}, http.StatusForbidden
		}
	}
	if toolName == "file_transfer" && !s.fileTransferCapable(target) {
		return map[string]any{"status": "failed", "error": "file_transfer requires an updated executor advertising file_transfer_version 1"}, http.StatusBadRequest
	}
	if toolName == "file_transfer" && v2TransferAction(firstString(args, "action")) && s.fileTransferVersion(target) < 2 {
		return map[string]any{"status": "failed", "error": "file_transfer action requires an executor advertising file_transfer_version 2"}, http.StatusBadRequest
	}
	secretValues := []string(nil)
	var markNotes []string
	r = withVaultUses(r, target, toolName)
	if toolName == "shell_exec" {
		marked, err := s.markShellArgs(r, target, args)
		if err != nil {
			s.auditToolDecision(r, target, toolName, callArgs, "deny", err.Error(), nil, http.StatusForbidden)
			return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
		}
		markNotes = marked.notes
		r = withShellMarkDisplay(r, marked.displayArgs)
		resolvedArgs, resolvedSecrets, err := s.resolveSecretEnvForMarked(r, target, marked)
		if err != nil {
			s.auditToolDecision(r, target, toolName, callArgs, "deny", err.Error(), nil, http.StatusForbidden)
			return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
		}
		if err := validateShellQueueEnvironment(resolvedArgs["env"]); err != nil {
			return map[string]any{"status": "failed", "error": err.Error()}, http.StatusBadRequest
		}
		args = resolvedArgs
		secretValues = resolvedSecrets
		r = withCallRequest(r, callRequest{Secrets: secretEnvTexts(marked.args["secret_env"])})
	} else if target != "hub" && target != "control:hub" {
		markedArgs, firstKey, err := s.markToolArgs(r, args)
		if err != nil {
			s.auditToolDecision(r, target, toolName, callArgs, "deny", err.Error(), nil, http.StatusForbidden)
			return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
		}
		args = markedArgs
		if containsSecretPlaceholder(args) {
			resolvedArgs, resolvedSecrets, err := s.substituteSecretArgsForRequest(r, args)
			if errors.Is(err, ErrSecretNotFound) {
				if filled, values, askErr := s.substituteBrowserSecret(r, target, toolName, args); askErr == nil || browserSecretRefusal(askErr) {
					resolvedArgs, resolvedSecrets, err = filled, values, explainBrowserSecret(firstKey, askErr)
				}
			}
			if err != nil {
				err = markUnknownFor(firstKey, err)
				s.auditToolDecision(r, target, toolName, callArgs, "deny", err.Error(), nil, http.StatusForbidden)
				return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
			}
			args = resolvedArgs
			secretValues = resolvedSecrets
		}
		r = withCallRequest(r, callRequest{Arguments: callArgs})
	}
	var attachedValues []string
	if r != nil {
		attachedValues, _ = r.Context().Value(adminMCPAttachKey{}).([]string)
	}
	secretValues = mergeMCPSecretValues(secretValues, mcpConfigHeaderSecretValues(toolName, args), attachedValues)
	if target != "hub" {
		releaseAuthAdmission(r)
	}
	durableRequestKey := ""
	shellName, hasShellTarget := strings.CutPrefix(target, "shell:")
	addressedShell := r != nil && hasShellTarget && shellName != "" && shellName == canonicalShellQueueName(shellName) &&
		toolName == "shell_exec" && filesystemACL == nil
	operation := func() (map[string]any, int) {
		if s.quorumControlOnly() && !addressedShell {
			ctx := context.Background()
			if r != nil {
				ctx = r.Context()
			}
			if err := s.verifyOwnerDispatch(ctx); err != nil {
				return unavailableExecutorQueue(err.Error()), http.StatusServiceUnavailable
			}
		}
		if target == "control:hub" {
			if toolName == "control_catalog" {
				return map[string]any{"server_id": target, "status": "completed", "response": s.controlCatalog(r, target, firstString(args, "section"))}, http.StatusOK
			}
			resp, status := s.callHubToolForRequest(r, toolName, args)
			return map[string]any{"server_id": target, "status": "completed", "response": resp}, status
		}
		if strings.HasPrefix(target, "control:") {
			backing := "shell:" + strings.TrimPrefix(target, "control:")
			if !containsString(controlToolNames(), toolName) {
				return map[string]any{"server_id": target, "status": "failed", "error": "tool is not exposed by control target"}, http.StatusBadRequest
			}
			if err := s.authorizeMCPConnectionOwner(r, backing, toolName, args); err != nil {
				return map[string]any{"server_id": target, "status": "failed", "error": err.Error()}, http.StatusForbidden
			}
			if toolName == "control_catalog" {
				return map[string]any{"server_id": target, "status": "completed", "response": s.controlCatalog(r, target, firstString(args, "section"))}, http.StatusOK
			}
			return s.callShellToolWithFilesystemACLForRequest(r, target, toolName, s.shellConnectionArguments(r, backing, toolName, args), background, timeout, requestTraceID(r), requestTraceParent(r), secretValues, nil, durableRequestKey), http.StatusOK
		}
		if target == "hub" {
			resp, status := s.callHubToolForRequest(r, toolName, args)
			// The hub envelope normally reports "completed" regardless of the
			// inner outcome. A code_mode run is explicitly fail-closed, so never
			// label a failed or refused script as completed.
			envelope := "completed"
			if toolName == codeModeTool && firstString(resp, "status") != "completed" {
				envelope = "failed"
			}
			return map[string]any{"server_id": target, "status": envelope, "response": resp}, status
		}
		if virtual, ok := virtualMCPDefinitions[target]; ok {
			resp, status := s.callVirtualMCP(virtual, AccessProfileIDFromRequest(r), toolName, args)
			return map[string]any{"server_id": target, "status": "completed", "response": resp}, status
		}
		if strings.HasPrefix(target, "shell:") {
			args = s.shellConnectionArguments(r, target, toolName, args)
			if addressedShell {
				// Only this fully authorized path can fence a local shell handoff
				// at acceptance. The marker never comes from a request header.
				r = r.WithContext(context.WithValue(r.Context(), localShellAdmissionKey{}, target))
			}
			return withSecretMarkNotes(s.callShellToolWithFilesystemACLForRequest(r, target, toolName, args, background, timeout, requestTraceID(r), requestTraceParent(r), secretValues, filesystemACL, durableRequestKey), markNotes), http.StatusOK
		}
		if strings.HasPrefix(target, "file:") {
			if !fileToolAllowed(toolName) {
				return map[string]any{"server_id": target, "status": "failed", "error": "tool is not exposed by file target"}, http.StatusBadRequest
			}
			resp := s.callShellToolWithFilesystemACLForRequest(r, target, toolName, args, background, timeout, requestTraceID(r), requestTraceParent(r), secretValues, filesystemACL, durableRequestKey)
			resp["server_id"] = target
			return resp, http.StatusOK
		}
		s.mu.Lock()
		child, isChild := s.exposedAgentByIDLocked(target)
		s.mu.Unlock()
		if isChild && isChildMCPAgent(child) {
			parent := firstString(child.Meta, "parent_server_id")
			ref := firstString(child.Meta, "child_ref")
			childArgs := childConnectionArguments(r, child, map[string]any{
				"ref": ref, "name": toolName, "arguments": args,
			})
			childACL, aclErr := filesystemACLForRequest(r, parent, "mcp_call", childArgs)
			if aclErr != nil {
				return map[string]any{"status": "failed", "error": aclErr.Error()}, http.StatusForbidden
			}
			if childACL != nil {
				server := strings.TrimPrefix(parent, "shell:")
				s.mu.Lock()
				capable := s.filesystemACLExecutorCapableLocked(server)
				s.mu.Unlock()
				if !capable {
					return map[string]any{"status": "failed", "error": "filesystem ACL requires an approved executor with filesystem_acl_version 1"}, http.StatusForbidden
				}
				return s.callShellToolWithReceiptTargetForRequest(r, parent, target, "mcp_call", childArgs, background, timeout, requestTraceID(r), requestTraceParent(r), secretValues, childACL, durableRequestKey), http.StatusOK
			}
			return s.callShellToolWithReceiptTargetForRequest(r, parent, target, "mcp_call", childArgs, background, timeout, requestTraceID(r), requestTraceParent(r), secretValues, nil, durableRequestKey), http.StatusOK
		}
		jobID := s.enqueueRelayWithTraceParentForRequest(r, target, "tools/call", map[string]any{"name": toolName, "arguments": args}, requestTraceID(r), requestTraceParent(r), durableRequestKey)
		if failure := s.relayEnqueueFailure(jobID); failure != nil {
			return failure, http.StatusServiceUnavailable
		}
		if background {
			response := map[string]any{"server_id": target, "status": "running", "background": true, "job_id": jobID}
			if traceID := requestTraceID(r); traceID != "" {
				response["trace_id"] = traceID
			}
			if parent := requestTraceParent(r); parent != "" {
				response["traceparent"] = parent
			}
			return response, http.StatusOK
		}
		return s.waitRelay(jobID, timeout), http.StatusOK
	}
	_, virtual := virtualMCPDefinitions[target]
	clientOperation := r != nil && !offlineShellMCP(r) && target != "hub" && target != "control:hub" && !virtual
	serverKey, repeated := false, false
	if clientOperation {
		if isReadOnlyTool(target, toolName) || childContinuationLooks(args) {
			key = ""
			r = r.WithContext(context.WithValue(r.Context(), clientOperationKey{}, key))
		} else if key == "" {
			var fromClient bool
			key, fromClient, repeated = s.keyForOperation(r, target, toolName, args)
			serverKey = !fromClient
		}
	} else {
		key = strings.TrimSpace(key)
	}
	if key == "" {
		response, status := operation()
		if taskResponseStatus(response) != http.StatusOK {
			status = taskResponseStatus(response)
		}
		s.auditToolDecision(r, target, toolName, args, "allow", "", response, status)
		return response, status
	}
	if len(key) > idempotencyKeyMax {
		return map[string]any{"detail": fmt.Sprintf("idempotency_key must be at most %d characters", idempotencyKeyMax)}, http.StatusBadRequest
	}
	fingerprintBytes, err := json.Marshal(struct {
		Target    string         `json:"target"`
		ToolName  string         `json:"tool_name"`
		Arguments map[string]any `json:"arguments"`
	}{target, toolName, args})
	if err != nil {
		return map[string]any{"detail": "arguments cannot be serialized for idempotency"}, http.StatusBadRequest
	}
	fingerprint := sha256Hex(fingerprintBytes)
	authorization := ""
	if r != nil {
		authorization = r.Header.Get("Authorization")
	}
	scope := sha256Hex([]byte(authorization))
	if clientOperation || r != nil && offlineShellMCP(r) {
		claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
		sub, client := firstString(claims, "sub"), firstString(claims, "client_id")
		if sub != "" && client != "" {
			connection := firstString(claims, "connection_id", "jti")
			// OAuth refresh preserves connection_id; a new connection starts a separate scope.
			if connection == "" && !serverKey {
				return map[string]any{"status": "failed", "error": "keyed retry requires an OAuth authorization with a stable connection identity; refresh the connection first", "executed": false}, http.StatusPreconditionRequired
			}
			identity, _ := json.Marshal([]string{"operation-v1", sub, client, connection, target, toolName})
			scope = sha256Hex(identity)
		}
	}
	entryKey := scope + ":" + key
	if r != nil {
		if sequence, ok := r.Context().Value(nativeOperationSequenceKey{}).(nativeOperationSequenceBinding); ok {
			if !clientOperation || sequence.target != target || toolName != "shell_exec" {
				return map[string]any{"status": "failed", "error": "sequenced operation routing unavailable", "executed": false}, http.StatusPreconditionRequired
			}
			entryKey = sequence.operation
		}
	}
	if background && toolName == "shell_exec" && strings.HasPrefix(target, "shell:") {
		if id := s.localDrainDelivery(target, entryKey); id != "" {
			return map[string]any{"server_id": target, "status": "running", "background": true, "job_id": id, "task_id": id, "idempotency_key": key}, http.StatusOK
		}
	}
	// Legacy standalone relays cannot deduplicate offers. Coalesce live requests
	// on this process only; never reserve their keys in the Server database.
	standaloneRelay := clientOperation && !hasShellTarget && !strings.HasPrefix(target, "control:") && !strings.HasPrefix(target, "file:") && !strings.HasPrefix(target, "mcp:shell:")
	if clientOperation && !standaloneRelay {
		// Only the executor owns replay. Keep a distinct response handle per delivery.
		durableRequestKey = entryKey
		r = r.WithContext(context.WithValue(r.Context(), clientOperationKey{}, key))
		response, status := operation()
		if code := taskResponseStatus(response); code != http.StatusOK {
			status = code
		}
		s.auditToolDecision(r, target, toolName, args, "allow", "", response, status)
		response["idempotency_key"] = key
		if repeated {
			noteRepeatedCall(response)
		}
		return response, status
	}
	if offlineShellMCP(r) {
		return s.replayOfflineSharedShell(r, entryKey, fingerprint, target, background)
	}
	durableRequestKey = entryKey
	if s.cfg.ConfigDir != "" && !standaloneRelay {
		return s.executeDurableTaskRequest(entryKey, fingerprint, func() (map[string]any, int) {
			response, status := operation()
			if taskResponseStatus(response) != http.StatusOK {
				status = taskResponseStatus(response)
			}
			s.auditToolDecision(r, target, toolName, args, "allow", "", response, status)
			return response, status
		}, r)
	}

	s.mu.Lock()
	now := time.Now()
	for existingKey, entry := range s.idempotency {
		if now.Sub(entry.CreatedAt) > idempotencyTTL {
			delete(s.idempotency, existingKey)
		}
	}
	if len(s.idempotency) >= idempotencyMaxSize {
		for existingKey, existingEntry := range s.idempotency {
			select {
			case <-existingEntry.Done:
				delete(s.idempotency, existingKey)
			default:
			}
			if len(s.idempotency) < idempotencyMaxSize {
				break
			}
		}
		if len(s.idempotency) >= idempotencyMaxSize {
			s.mu.Unlock()
			return map[string]any{"detail": "idempotency store is temporarily full; retry later"}, http.StatusTooManyRequests
		}
	}
	if entry := s.idempotency[entryKey]; entry != nil {
		if entry.Fingerprint != fingerprint {
			s.mu.Unlock()
			return map[string]any{"detail": "idempotency_key was already used for different target, tool_name, or arguments"}, http.StatusConflict
		}
		done := entry.Done
		s.mu.Unlock()
		select {
		case <-done:
			s.mu.Lock()
			response, status := cloneMap(entry.Response), entry.Status
			caller, receiptACL := entry.Caller, entry.FilesystemACL
			s.mu.Unlock()
			if err := s.authorizeTaskReceipt(r, caller, receiptACL); err != nil {
				return map[string]any{"status": "failed", "error": "task receipt is not available under the current client profile"}, http.StatusForbidden
			}
			return response, status
		case <-time.After(timeout):
			return map[string]any{"status": "running", "idempotency_key": key, "message": "the original MCP call is still running"}, http.StatusAccepted
		}
	}
	entry := &idempotencyEntry{Fingerprint: fingerprint, CreatedAt: now, Done: make(chan struct{}), Caller: taskCallerFromRequest(r), FilesystemACL: cloneFilesystemACLPolicy(filesystemACL)}
	s.idempotency[entryKey] = entry
	s.mu.Unlock()

	response, status := operation()
	s.auditToolDecision(r, target, toolName, args, "allow", "", response, status)
	if standaloneRelay {
		response["idempotency_key"] = key
	}
	s.mu.Lock()
	entry.JobID = firstString(response, "job_id")
	entry.Response = cloneMap(response)
	entry.Status = status
	close(entry.Done)
	if entry.JobID != "" {
		if err := s.saveTaskStateLocked(entry.JobID); err != nil {
			log.Printf("task/idempotency state save failed: %v", err)
		}
	}
	s.mu.Unlock()
	return response, status
}

func approvalArguments(args map[string]any) (map[string]any, string) {
	callArgs := cloneMap(args)
	approvalID := firstString(callArgs, "approval_id")
	delete(callArgs, "approval_id")
	return callArgs, approvalID
}

func (s *Server) approvalGate(r *http.Request, target, toolName string, args map[string]any, approvalID string) (map[string]any, bool) {
	profile, bound := AccessProfileFromRequest(r)
	if !bound || profile.ApprovalMode != approvalModeAskBeforeWrite {
		return nil, false
	}
	if isCodeModeContainer(target, toolName) {
		// A script container has no side effect of its own. Each nested
		// operation is gated on its own target/tool/action, so the container
		// must not consume the caller's write approval for the whole script.
		return nil, false
	}
	if !operationIsWrite(target, toolName, args) || profileRuleAllowsRead(r, target, toolName, args) || s.followsOwnChildCall(target, args) {
		return nil, false
	}
	actor := s.actorForRequest(r)
	digestBytes, err := json.Marshal(args)
	if err != nil {
		return map[string]any{"status": "failed", "error": "arguments cannot be serialized"}, true
	}
	digest := sha256Hex(digestBytes)
	now := s.now()
	if approvalID != "" {
		s.mu.Lock()
		approval := s.approvals[approvalID]
		if approval != nil && approvalMatches(*approval, profile.ID, actor, target, toolName, digest, s.now()) {
			approval.Status = "consumed"
			s.mu.Unlock()
			return nil, false
		}
		s.mu.Unlock()
	}
	approval := &approvalRequest{
		ID: newID(), ProfileID: profile.ID, Actor: actor, Target: target, Tool: toolName,
		ArgumentsDigest: digest, CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute), Status: "pending",
	}
	s.mu.Lock()
	if s.cfg.ApprovalInbox && s.localShellIdentityLocked(target) != nil {
		if len(digestBytes) > 16384 {
			s.mu.Unlock()
			return map[string]any{"status": "failed", "error": "action too large for approval inbox"}, true
		}
		approval.inboxAction = string(digestBytes)
	}
	if approval.inboxAction != "" {
		for id, old := range s.approvals {
			if old.inboxAction != "" && !now.Before(old.ExpiresAt) {
				delete(s.approvals, id)
			}
		}
	}
	if len(s.approvals) >= 256 {
		s.mu.Unlock()
		return map[string]any{"status": "failed", "error": "approval queue is full"}, true
	}
	s.approvals[approval.ID] = approval
	s.mu.Unlock()
	if approval.inboxAction != "" {
		s.notifyInbox()
	}
	return map[string]any{
		"status": "approval_required", "approval_id": approval.ID,
		"expires_at": approval.ExpiresAt, "target": target, "tool": toolName,
		"message": "An administrator must approve this write before execution.",
	}, true
}

func (s *Server) boundedAutonomousGate(r *http.Request, target, toolName string, args map[string]any) (map[string]any, bool) {
	profile, bound := AccessProfileFromRequest(r)
	if !bound || profile.ApprovalMode != approvalModeBoundedAutonomous {
		return nil, false
	}
	if isCodeModeContainer(target, toolName) {
		// The container never consumes write budget; the nested operations do.
		return nil, false
	}
	if !operationIsWrite(target, toolName, args) || profileRuleAllowsRead(r, target, toolName, args) || s.followsOwnChildCall(target, args) {
		return nil, false
	}
	key := profile.ID + "\x00" + s.actorForRequest(r)
	now := s.now()
	s.mu.Lock()
	budget := s.autonomous[key]
	if budget == nil || !now.Before(budget.WindowStart.Add(autonomousWindowSize)) {
		budget = &autonomousBudget{WindowStart: now}
		s.autonomous[key] = budget
	}
	if budget.Count >= autonomousCallLimit {
		retryAt := budget.WindowStart.Add(autonomousWindowSize)
		s.mu.Unlock()
		return map[string]any{
			"status":   "bounded_autonomous_limit",
			"retry_at": retryAt,
			"limit":    autonomousCallLimit,
			"window":   autonomousWindowSize.String(),
			"message":  "The bounded autonomous write budget is exhausted; retry after the window.",
		}, true
	}
	budget.Count++
	s.mu.Unlock()
	return nil, false
}

func isReadOnlyTool(target, toolName string) bool {
	if target == "hub" && toolName == "ro" {
		return true
	}
	if target == "hub" && toolName == "exec" {
		return false
	}
	if target == "control:hub" {
		return toolName == "control_catalog" || isReadOnlyTool("hub", toolName)
	}
	if strings.HasPrefix(target, "control:") {
		return toolName == "mcp_tools" || toolName == "control_catalog"
	}
	if toolName == "resources/list" || toolName == "resources/read" {
		return true
	}
	if target == "hub" {
		switch toolName {
		case callsRecentTool, "expand", "discover", "search", "demo", "resource_receipt", "list_mcp_servers", "listMcpServers", "list_mcp_agents", "listMcpAgents", "pending", "list_pending_servers", "hub_status", "status", "schema", "list_mcp_tools", "listMcpTools", "job", "get_mcp_job", "getMcpJob", "settings_schema", "settings_get", "settings_history", "stale_cleanup_preview", "agent_policy_get", "agent_tombstones", "handover_status", "diagnose", webhookRoutesListTool, webhookJobGetTool:
			return true
		default:
			return false
		}
	}
	if strings.HasPrefix(target, "shell:") {
		return toolName == "system_inspect" || toolName == "system_resource_summary"
	}
	return false
}

func (s *Server) actorForRequest(r *http.Request) string {
	if r == nil {
		return "anonymous"
	}
	if principal, ok := s.airlockUIIdentity(r); ok {
		return "airlock:" + principal.UserID
	}
	if s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken) {
		return "legacy_ctl"
	}
	if claims, ok := r.Context().Value(authClaimsContextKey{}).(map[string]any); ok {
		if actor := firstString(claims, "client_id", "sub"); actor != "" {
			return actor
		}
		return "scoped_connection"
	}
	if s.adminSessionValid(r) {
		return "admin_session"
	}
	return "anonymous"
}

func sha256Hex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func (s *Server) auditToolDecision(r *http.Request, target, toolName string, args map[string]any, decision, reason string, response map[string]any, status int) {
	if r != nil && r.Context().Value(adminMCPAttachKey{}) != nil && toolName == "mcp_manage" && firstString(args, "action") == "upsert" {
		args = map[string]any{"action": "upsert", "config": map[string]any{"ref": firstString(mapValue(args["config"]), "ref")}}
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		encoded = []byte("<unserializable>")
	}
	resultReference := "none"
	if response != nil {
		resultReference = firstString(response, "job_id", "id")
		if resultReference == "" {
			resultReference = "inline"
		}
	}
	actor := "anonymous"
	identityFields := map[string]any{}
	if r != nil {
		if s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken) {
			actor = "legacy_ctl"
		} else if claims, ok := r.Context().Value(authClaimsContextKey{}).(map[string]any); ok {
			actor = firstString(claims, "client_id", "sub")
			identityFields["client_id"] = firstString(claims, "client_id")
			origin := executionOriginForCaller(taskCallerFromRequest(r))
			identityFields["connection_id"] = origin.ConnectionID
			identityFields["connection_name"] = origin.ConnectionName
			identityFields["profile_name"] = origin.ProfileName
			identityFields["native_session_status"] = origin.NativeSessionStatus
			identityFields["caller_client"] = origin.CallerClient
			identityFields["caller_session"] = origin.CallerSession
			identityFields["caller_session_source"] = origin.CallerSessionSource
			identityFields["caller_account"] = origin.CallerAccount
			identityFields["subject"] = firstString(claims, "sub")
			identityFields["jti"] = firstString(claims, "jti")
			if actor == "" {
				actor = "scoped_connection"
			}
		} else if s.adminSessionValid(r) {
			actor = "admin_session"
		}
	}
	argumentKeys := make([]string, 0, len(args))
	for key := range args {
		argumentKeys = append(argumentKeys, key)
	}
	sort.Strings(argumentKeys)
	fields := map[string]any{
		"argument_keys":    argumentKeys,
		"actor":            actor,
		"profile_id":       AccessProfileIDFromRequest(r),
		"target":           target,
		"tool":             toolName,
		"policy_decision":  decision,
		"arguments_digest": sha256Hex(encoded),
		"result_reference": resultReference,
		"status":           status,
		"access_mode":      requestAccessMode(r),
	}
	if r != nil {
		fields["method"] = r.Method
		// Record known static routing paths only, never user input or secrets.
		switch r.URL.Path {
		case "/mcp", "/mcp-relay/call", "/mcp-relay/call_mcp_tool", "/mcp-prompt/call":
			fields["endpoint"] = r.URL.Path
		}
	}
	if reason != "" {
		fields["policy_reason"] = reason
	}
	if traceID := requestTraceID(r); traceID != "" {
		fields["trace_id"] = traceID
	}
	for key, value := range identityFields {
		if value != "" {
			fields[key] = value
		}
	}
	s.mu.Lock()
	s.addAuditLocked("tool_policy_decision", fields)
	s.mu.Unlock()
}

func toolArgsFromJSON(raw string) (map[string]any, error) {
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, fmt.Errorf("args_json must be a JSON object: %w", err)
	}
	if args == nil {
		return nil, fmt.Errorf("args_json must be a JSON object")
	}
	return args, nil
}

func toolArgsFromTopLevel(req map[string]any) map[string]any {
	reserved := map[string]bool{
		"target": true, "server_id": true, "agent_id": true,
		"tool": true, "tool_name": true, "name": true,
		"arguments": true, "args": true, "args_json": true,
		"background":           true,
		"detail":               true,
		"context":              true,
		"idempotency_key":      true,
		"schema_version":       true,
		"schema_digest_sha256": true,
	}
	args := map[string]any{}
	for k, v := range req {
		if reserved[k] || v == nil {
			continue
		}
		args[k] = v
	}
	return args
}

func withActionToolHints(resp map[string]any, target string) map[string]any {
	response := mapValue(resp["response"])
	rawTools, ok := response["tools"].([]map[string]any)
	if !ok {
		if items, ok := response["tools"].([]any); ok {
			rawTools = make([]map[string]any, 0, len(items))
			for _, item := range items {
				if tool, ok := item.(map[string]any); ok {
					rawTools = append(rawTools, tool)
				}
			}
		}
	}
	for _, tool := range rawTools {
		name := firstString(tool, "name")
		if name == "" {
			continue
		}
		hint := map[string]any{"operationId": "callMcpTool", "target": target, "tool_name": name}
		for _, field := range actionShortcutFields(tool) {
			hint[field] = "<" + field + ">"
		}
		tool["gptadmin_action_call"] = hint
	}
	return resp
}

func actionShortcutFields(tool map[string]any) []string {
	schema := mapValue(tool["inputSchema"])
	props := mapValue(schema["properties"])
	out := []string{}
	for _, key := range []string{"cmd", "query", "cwd", "timeout", "run_as_user"} {
		if _, ok := props[key]; ok {
			out = append(out, key)
		}
	}
	return out
}

func (s *Server) mcpRelayShellExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if err := authorizeToolCall(r, "shell:direct", "shell_exec"); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	var req map[string]any
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	if err := s.normalizePublicTargetArgs(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	target := firstString(req, "target", "server_id", "agent_id")
	if err := validateShellExecArguments(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	selectedTarget, status, detail := s.selectMCPRelayTarget(target)
	if status != http.StatusOK {
		writeJSON(w, status, map[string]any{"detail": detail})
		return
	}
	target = selectedTarget
	if !strings.HasPrefix(target, "shell:") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "target must be a shell:* agent"})
		return
	}
	args := map[string]any{
		"cwd":         req["cwd"],
		"timeout":     req["timeout"],
		"run_as_user": firstString(req, "run_as_user", "user"),
	}
	if argv, exists := req["argv"]; exists {
		args["argv"] = argv
	} else {
		args["cmd"] = firstString(req, "cmd", "command")
	}
	if source, exists := req["stdin"]; exists {
		args["stdin"] = source
	}
	if err := validateShellQueueEnvironment(req["env"]); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	if raw, ok := req["secret_env"]; ok {
		args["secret_env"] = raw
	}
	r = requestWithInstructionContext(r, req)
	resp, responseStatus := s.executeMCPTool(r, target, "shell_exec", args, truthy(req["background"]), timeoutFromReq(req, s.cfg.DefaultTimeout), firstString(req, "idempotency_key"))
	masked := s.maskOutput(r, resp, false)
	if responseStatus == http.StatusOK {
		masked = shellSecretHint("shell_exec", masked)
	}
	writeJSON(w, responseStatus, masked)
}

func (s *Server) mcpRelayJob(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimPrefix(r.URL.Path, "/mcp-relay/get_mcp_job/")
	jobID = strings.TrimPrefix(jobID, "/mcp-relay/job/")
	jobID, _ = url.PathUnescape(strings.Trim(jobID, "/"))
	if jobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing job_id"})
		return
	}
	outputDetail := r.URL.Query().Get("detail")
	if err := validateToolOutputDetail(outputDetail); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	ack := r.URL.Query().Get("ack") == "true" || r.URL.Query().Get("ack") == "1"
	if response, found := s.childSchemaJobForRequest(r, jobID); found {
		writeJSON(w, http.StatusOK, s.formatSchemaJobOutput(s.withSchemaContractMetadata(response), outputDetail))
		return
	}
	s.mu.Lock()
	if err := s.refreshTaskRecordsLocked(jobID); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
		return
	}
	relay := s.relayJobs[jobID]
	shell := s.shellJobs[jobID]
	if needsClientReceipt(r, shell) {
		relay, shell = nil, nil
	}
	var relayCaller, shellCaller *taskCaller
	var shellACL *filesystemACLPolicy
	if relay != nil && relay.Caller != nil {
		caller := *relay.Caller
		relayCaller = &caller
	}
	if shell != nil {
		if shell.Caller != nil {
			caller := *shell.Caller
			shellCaller = &caller
		}
		shellACL = cloneFilesystemACLPolicy(shell.FilesystemACL)
	}
	s.mu.Unlock()
	if relay != nil {
		if err := s.authorizeTaskReceipt(r, relayCaller, nil); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
			return
		}
		s.mu.Lock()
		if s.relayJobs[jobID] != relay {
			s.mu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
			return
		}
		resp := relayJobResponse(relay)
		if ack && (relay.Status == "completed" || relay.Status == "failed") {
			if err := s.deleteTaskRecordLocked("relay", jobID, relay.Revision); err != nil {
				s.mu.Unlock()
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
				return
			}
			delete(s.relayJobs, jobID)
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, s.maskOutput(r, s.formatToolOutput(resp, "", outputDetail), false))
		return
	}
	if shell != nil {
		if err := s.authorizeTaskReceipt(r, shellCaller, shellACL); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
			return
		}
		s.mu.Lock()
		if s.shellJobs[jobID] != shell {
			s.mu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
			return
		}
		resp := s.shellJobView(shell)
		acknowledge := ack && (shell.Status == "completed" || shell.Status == "failed")
		if acknowledge {
			copy := s.terminalCopyLocked(shell)
			if copy != nil {
				copy.Job = nil
				// A delayed upload cannot resurrect an acknowledged receipt even
				// if retention is increased to its configured maximum later.
				copy.Expires = shell.DoneAt + 720*3600
				s.mu.Unlock()
				err := s.sendTerminalCopy(r.Context(), copy)
				s.mu.Lock()
				if err != nil || s.shellJobs[jobID] != shell {
					s.mu.Unlock()
					writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "receipt revocation unavailable; retry"})
					return
				}
			}
			if err := s.deleteTaskRecordLocked("shell", jobID, shell.Revision); err != nil {
				s.mu.Unlock()
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "task state unavailable; retry"})
				return
			}
			delete(s.shellJobs, jobID)
		}
		s.mu.Unlock()
		result := s.presentTokenOutput(r, "job", map[string]any{"id": jobID, "detail": outputDetail, "ack": acknowledge}, resp)
		writeJSON(w, http.StatusOK, shellSecretHint(shell.ToolName, s.maskOutput(r, result, false)))
		return
	}
	if clientHistoryID(jobID) && len(s.historySources(r, jobID)) > 0 {
		if j, complete := s.clientHistoryTask(r, jobID, ""); j != nil {
			result := s.presentTokenOutput(r, "job", map[string]any{"id": jobID, "detail": outputDetail}, s.shellJobView(j))
			writeJSON(w, http.StatusOK, s.maskOutput(r, result, false))
		} else if complete {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"detail": "history unavailable", "code": readOffline.Code, "id": jobID,
				"retryable": readOffline.Retryable, "retry_action": "lookup",
			})
		}
		return
	}
	if s.forwardRememberedRemoteJob(w, r, jobID, outputDetail, ack) {
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown job"})
}

func (s *Server) enqueueRelay(agentID, method string, params map[string]any) string {
	return s.enqueueRelayWithTrace(agentID, method, params, "")
}

func (s *Server) enqueueRelayWithTrace(agentID, method string, params map[string]any, traceID string) string {
	return s.enqueueRelayWithTraceParent(agentID, method, params, traceID, "")
}

func (s *Server) enqueueRelayWithTraceParent(agentID, method string, params map[string]any, traceID, traceParent string, requestKeys ...string) string {
	return s.enqueueRelayWithTraceParentForRequest(nil, agentID, method, params, traceID, traceParent, requestKeys...)
}

func (s *Server) enqueueRelayWithTraceParentForRequest(r *http.Request, agentID, method string, params map[string]any, traceID, traceParent string, requestKeys ...string) string {
	id, createdAt := s.newOwnerTaskID(s.localReadbackOwnerID())
	s.mu.Lock()
	s.relayJobs[id] = &relayJob{ID: id, AgentID: agentID, MachineID: s.taskMachineIdentityLocked(agentID), Caller: taskCallerFromRequest(r), TraceID: traceID, TraceParent: traceParent, Method: method, Params: params, CreatedAt: createdAt, Status: "queued"}
	if len(requestKeys) > 0 {
		s.relayJobs[id].RequestKey = requestKeys[0]
	}
	fields := map[string]any{"server_id": agentID, "job_id": id, "method": method}
	if traceID != "" {
		fields["trace_id"] = traceID
	}
	if traceParent != "" {
		fields["traceparent"] = traceParent
	}
	s.addAuditLocked("mcp_enqueue", fields)
	owner, err := s.ensureTaskOwnerLocked()
	if err == nil {
		s.relayJobs[id].OwnerID = owner
		err = s.saveTaskStateLocked(id)
	}
	if err != nil {
		s.relayJobs[id].Status = "failed"
		s.relayJobs[id].Error = taskPersistenceFailure(err)["error"]
		s.relayJobs[id].DoneAt = nowFloat()
	} else {
		s.recordVaultUsesLocked(r, id)
		s.relayQueues[agentID] = append(s.relayQueues[agentID], id)
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	return id
}

func (s *Server) waitRelay(jobID string, timeout time.Duration) map[string]any {
	deadline := time.Now().Add(timeout)
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if err := s.refreshTaskRecordsLocked(jobID); err != nil {
			return taskPersistenceFailure(err)
		}
		job := s.relayJobs[jobID]
		if job == nil {
			return map[string]any{"status": "failed", "error": "unknown job", "job_id": jobID}
		}
		if job.Status == "completed" || job.Status == "failed" || job.Status == "cancelled" {
			return relayJobResponse(job)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return map[string]any{"server_id": job.AgentID, "status": "running", "background": true, "job_id": jobID, "message": "MCP relay job is still running"}
		}
		waitCond(s.cond, minDuration(remaining, 500*time.Millisecond))
	}
}

func relayJobResponse(job *relayJob) map[string]any {
	response := map[string]any{"server_id": job.AgentID, "status": job.Status, "job_id": job.ID}
	if job.TraceID != "" {
		response["trace_id"] = job.TraceID
	}
	if job.TraceParent != "" {
		response["traceparent"] = job.TraceParent
	}
	if job.Status == "failed" {
		response["error"] = job.Error
		return response
	}
	response["response"] = spillFriendly(job.Result)
	return response
}

func shellJobResponse(job *shellJob) map[string]any {
	out := map[string]any{"server_id": "shell:" + job.Server, "status": job.Status, "job_id": job.ID, "task_id": job.ID}
	if job.TraceID != "" {
		out["trace_id"] = job.TraceID
	}
	if job.TraceParent != "" {
		out["traceparent"] = job.TraceParent
	}
	if job.Result != nil {
		structured := map[string]any{"server": job.Server, "result": redactSecretValues(job.Result, job.SecretValues)}
		if resources := shellJobOutputResources(job); len(resources) > 0 {
			structured["resources"] = resources
		}
		out["response"] = map[string]any{"content": []map[string]any{{"type": "text", "text": "shell_exec completed on " + job.Server}}, "structuredContent": structured}
	}
	if job.Error != nil {
		out["error"] = redactSecretValues(job.Error, job.SecretValues)
	}
	return out
}

func (s *Server) callHubTool(name string, args map[string]any) (map[string]any, int) {
	return s.callHubToolForRequest(nil, name, args)
}

func (s *Server) callHubToolForRequest(r *http.Request, name string, args map[string]any) (map[string]any, int) {
	if retired := retiredRootTool(name); retired != nil {
		return retired, http.StatusBadRequest
	}
	r = requestWithInstructionContext(r, args)
	if failure := s.requireFacadeInstructionContext(r, name, args); failure != nil {
		return failure, http.StatusPreconditionRequired
	}
	args = withoutInstructionContext(args)
	if isSecretHubTool(name) {
		result := mapValue(s.secretToolForRequest(r, name, args))
		if firstString(result, "status") == "failed" {
			return result, http.StatusBadRequest
		}
		return result, http.StatusOK
	}
	if name == "job" {
		if err := s.authorizePublicFacade(r, name, args); err != nil {
			return map[string]any{"status": "failed", "error": err.Error()}, http.StatusForbidden
		}
	}
	if name == "schema" || name == "discover" || name == "job" {
		result := mapValue(s.appsSDKCallForRequest(r, name, args))
		if firstString(result, "status") == "failed" {
			return result, http.StatusBadRequest
		}
		return result, http.StatusOK
	}
	if name == "access_clients" || name == "operations" {
		return s.callAccessClientTool(r, name, args)
	}
	if name == "access_profiles" {
		return s.callAccessProfileTool(r, args)
	}
	if name == "instruction_sets" {
		return s.callInstructionSetTool(r, args)
	}
	if name == "handover_status" {
		return hubHandoverStatus(), http.StatusOK
	}
	if name == "handover_start" {
		return s.startHubHandover(s.actorForRequest(r))
	}
	if name == "diagnose" {
		return s.diagnoseHub(), http.StatusOK
	}
	if isNetworkProxyHubTool(name) {
		return s.callNetworkProxyTool(AccessProfileIDFromRequest(r), name, args)
	}
	if isWebhookHubTool(name) {
		return s.callWebhookHubTool(name, args)
	}
	if name == "expand" {
		return s.expandOperation(r, args), http.StatusOK
	}
	if name == callsRecentTool {
		return s.callsRecent(r, args)
	}
	if name == "resource_receipt" {
		return s.appsSDKResourceReceipt(r, firstString(args, "uri")), http.StatusOK
	}
	if name == "search" {
		return s.searchToolsForRequest(r, args), http.StatusOK
	}
	if name == publishPortTool {
		return s.publishPort(r, args)
	}
	if name == fileShareToolName {
		return s.fileShareForRequest(r, args)
	}
	if name == exposeToolName {
		if !s.exposeOffered(r) {
			return s.exposeRefusal(r)
		}
		if !s.requestHasAdminRole(r) {
			return map[string]any{"status": "failed", "error": "expose_service requires an administrator or owner"}, http.StatusForbidden
		}
		return s.exposeForRequest(r, args)
	}
	if name == fleetTransferToolName {
		return s.fleetTransferForRequest(r, args)
	}
	if name == codeModeTool {
		return s.callCodeModeTool(r, args)
	}
	if name == "ro" {
		return s.callCodeModeToolMode(r, args, true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fields := map[string]any{"tool": name}
	if traceID := requestTraceID(r); traceID != "" {
		fields["trace_id"] = traceID
	}
	s.addAuditLocked("hub_tool", fields)
	switch name {
	case "discover", "listMcpServers", "list_mcp_servers":
		servers := s.publicServersLockedWithDetail(nil, fullDetailRequested(args["detail"]))
		return map[string]any{"servers": servers, "mesh": s.meshSummaryLocked()}, http.StatusOK
	case "listMcpAgents", "list_mcp_agents":
		agents := s.publicAgentsLocked(nil)
		return map[string]any{"agents": agents}, http.StatusOK
	case "pending", "list_pending_servers":
		pending := make([]map[string]any, 0)
		for _, agent := range s.agents {
			if agent != nil && agent.Status == "awaiting_approval" {
				entry := agentAsServer(*agent)
				entry["identity"] = shellIdentityView(agent.Meta)
				pending = append(pending, entry)
			}
		}
		return map[string]any{"pending": pending, "count": len(pending)}, http.StatusOK
	case "approve_pending_server":
		target := firstString(args, "server_id", "agent_id", "name")
		if target == "" {
			return map[string]any{"error": "server_id or name is required"}, http.StatusBadRequest
		}
		if _, exists := s.agents[target]; !exists && !strings.HasPrefix(target, "shell:") {
			target = "shell:" + target
		}
		agent := s.agents[target]
		if agent == nil || agent.Status != "awaiting_approval" {
			return map[string]any{"error": "pending server not found", "server_id": target}, http.StatusNotFound
		}
		pin := pendingShellPin(agent)
		var refreshed map[string]any
		var reason string
		if agent.Kind == "virtual_shell" && shellIdentityView(agent.Meta)["identity_unknown"] == true {
			refreshed, reason = s.waitForShellIdentityLocked(r, target, pin)
			agent = s.agents[target]
			if agent == nil || agent.Status != "awaiting_approval" {
				return map[string]any{"error": "pending server not found", "server_id": target}, http.StatusNotFound
			}
			if pendingShellPin(agent) != pin {
				return map[string]any{"error": "pending server changed during identity refresh", "server_id": target}, http.StatusConflict
			}
		}
		previous := *agent
		agent.Meta = cloneMap(agent.Meta)
		if agent.Kind == "virtual_shell" {
			mergeShellIdentity(agent.Meta, refreshed)
			mergeShellIdentity(agent.Meta, s.executorMetaForTargetLocked(target, pin))
			recordShellIdentity(agent.Meta, reason)
		}
		// Relay agents stay pending until their signed enrollment proof collects
		// the agent-bound credential. Shell agents become online immediately.
		if _, relay := s.relayEnrollments[target]; !relay {
			agent.Status = "online"
		}
		agent.LastSeen = nowFloat()
		agent.Meta["approved"] = true
		if err := s.saveRegistryStateLocked(); err != nil {
			*agent = previous
			if s.quorumControlOnly() {
				s.quorumAuthorityActiveWriter.Store(false)
			}
			return map[string]any{"error": "executor approval could not be confirmed"}, http.StatusServiceUnavailable
		}
		s.addAuditLocked("approve_pending_server", map[string]any{"agent_id": target})
		if probe := s.pendingShellRefreshes[target]; probe != nil && probe.challenge == "" {
			delete(s.pendingShellRefreshes, target)
			close(probe.wake)
		}
		return map[string]any{"ok": true, "status": "approved", "server_id": target, "identity": shellIdentityView(agent.Meta)}, http.StatusOK
	case "settings_schema":
		return map[string]any{"schema": hubSettingsSchema()}, http.StatusOK
	case "settings_get":
		result := map[string]any{"settings": s.hubSettingsLocked(), "revision": s.settingsRevision, "schema_version": 1}
		if limits := s.contentEffectiveLimits; limits != nil {
			result["effective_output_limits"] = map[string]any{"content_source_max_bytes": limits.MaxSourceBytes, "content_total_max_bytes": limits.MaxTotalBytes, "content_max_sources": limits.MaxSources, "content_ttl_seconds": int(limits.TTL / time.Second)}
		}
		return result, http.StatusOK
	case "settings_set":
		updates := args
		if nested := mapValue(args["settings"]); len(nested) > 0 {
			updates = nested
		}
		if raw, changingBindings := updates["public_app_bindings"]; changingBindings {
			expected, ok := publicBindingExpectedRevision(args["expected_revision"])
			if !ok || expected != s.settingsRevision {
				return map[string]any{"error": "public app bindings require the current expected_revision", "revision": s.settingsRevision}, http.StatusConflict
			}
			value, err := validateHubSettingValue("public_app_bindings", raw)
			if err != nil {
				return map[string]any{"error": err.Error()}, http.StatusBadRequest
			}
			for slug := range value.(map[string]any) {
				if s.publicBindingCollidesLocked(slug) {
					return map[string]any{"error": "public app binding collides with a canonical target"}, http.StatusBadRequest
				}
			}
		}
		_, changingToolLists := updates[connectionToolListsSetting]
		if changingToolLists {
			// The value holds every connection, so a stale write would drop a list.
			if expected, ok := publicBindingExpectedRevision(args["expected_revision"]); !ok || expected != s.settingsRevision {
				return map[string]any{"error": connectionToolListsSetting + " requires the current expected_revision", "revision": s.settingsRevision}, http.StatusConflict
			}
			lists, err := validateConnectionToolLists(updates[connectionToolListsSetting])
			if err != nil {
				return map[string]any{"error": err.Error()}, http.StatusBadRequest
			}
			if id, unknown := s.unknownListedConnectionLocked(mapValue(lists)); unknown {
				return map[string]any{"error": fmt.Sprintf("%s: no connection uses id %q. Take id from access_clients list: the row with token_kind oauth for an app that signed in, or the token's own row, not its client_id", connectionToolListsSetting, id)}, http.StatusBadRequest
			}
		}
		previousSettings := cloneMap(s.settings.Values)
		previousRevision := s.settingsRevision
		previousHistory := append([]settingsRevision(nil), s.settingsHistory...)
		changed, err := s.applyHubSettingsLocked(updates)
		if err != nil {
			return map[string]any{"error": err.Error()}, http.StatusBadRequest
		}
		if len(changed) == 0 {
			return map[string]any{"ok": true, "settings": s.hubSettingsLocked(), "revision": s.settingsRevision, "changed": changed}, http.StatusOK
		}
		revision := s.recordSettingsRevisionLocked(s.actorForRequest(r), "mcp_or_admin", changed)
		var removed []string
		if _, bindingChange := changed["public_app_bindings"]; !bindingChange && !changingToolLists {
			removed = s.cleanupStaleMCPAgentsLocked()
		}
		s.addAuditLocked("hub_settings_changed", map[string]any{"revision": revision.Revision, "actor": revision.Actor, "changed": changed, "removed_stale_mcp": removed})
		if err := s.saveRegistryStateLocked(); err != nil {
			s.settings.Values = previousSettings
			s.settingsRevision = previousRevision
			s.settingsHistory = previousHistory
			return map[string]any{"error": "failed to persist settings"}, http.StatusInternalServerError
		}
		return map[string]any{"ok": true, "settings": s.hubSettingsLocked(), "revision": revision, "changed": changed, "removed_stale_mcp": removed}, http.StatusOK
	case "settings_history":
		history := append([]settingsRevision(nil), s.settingsHistory...)
		return map[string]any{"revision": s.settingsRevision, "history": history}, http.StatusOK
	case "settings_rollback":
		revisionID, _ := int64FromAny(args["revision"])
		if revisionID <= 0 {
			return map[string]any{"error": "revision must be positive"}, http.StatusBadRequest
		}
		// Rollback is also a binding mutation and must not silently move a URL.
		for _, prior := range s.settingsHistory {
			priorBinding, present := prior.Values["public_app_bindings"]
			if prior.Revision == revisionID && present && fmt.Sprint(priorBinding) != fmt.Sprint(s.hubSettingsLocked()["public_app_bindings"]) {
				expected, ok := publicBindingExpectedRevision(args["expected_revision"])
				if !ok || expected != s.settingsRevision {
					return map[string]any{"error": "public app bindings require the current expected_revision", "revision": s.settingsRevision}, http.StatusConflict
				}
			}
		}
		previousSettings := cloneMap(s.settings.Values)
		previousRevision := s.settingsRevision
		previousHistory := append([]settingsRevision(nil), s.settingsHistory...)
		revision, err := s.rollbackSettingsLocked(revisionID, s.actorForRequest(r), "rollback")
		if err != nil {
			return map[string]any{"error": err.Error()}, http.StatusNotFound
		}
		s.addAuditLocked("hub_settings_rollback", map[string]any{"target_revision": revisionID, "new_revision": revision.Revision, "actor": revision.Actor})
		if err := s.saveRegistryStateLocked(); err != nil {
			s.settings.Values = previousSettings
			s.settingsRevision = previousRevision
			s.settingsHistory = previousHistory
			return map[string]any{"error": "failed to persist settings"}, http.StatusInternalServerError
		}
		return map[string]any{"ok": true, "settings": s.hubSettingsLocked(), "revision": revision}, http.StatusOK
	case "stale_cleanup_preview":
		items := s.registryCleanupCandidatesLocked(true)
		eligible := 0
		for _, item := range items {
			if item["eligible"] == true {
				eligible++
			}
		}
		return map[string]any{"candidates": items, "eligible_count": eligible, "total_stale": len(items)}, http.StatusOK
	case "stale_cleanup_run":
		removed := []string{}
		selected := map[string]bool{}
		if values, exists := args["agent_ids"]; exists {
			for _, id := range stringSlice(values) {
				selected[id] = true
			}
			if len(selected) == 0 {
				return map[string]any{"error": "agent_ids must not be empty"}, http.StatusBadRequest
			}
		}
		for _, item := range s.registryCleanupCandidatesLocked(true) {
			id := firstString(item, "agent_id")
			if len(selected) > 0 && !selected[id] {
				continue
			}
			if item["eligible"] == true || (selected[id] && item["reason"] == "retention_not_reached") {
				id := firstString(item, "agent_id")
				if s.deleteStaleAgentLocked(id, "manual_cleanup") {
					removed = append(removed, id)
				}
			}
		}
		s.addAuditLocked("stale_mcp_manual_cleanup", map[string]any{"actor": s.actorForRequest(r), "removed": removed})
		if err := s.saveRegistryStateLocked(); err != nil {
			return map[string]any{"error": "failed to persist cleanup"}, http.StatusInternalServerError
		}
		return map[string]any{"ok": true, "removed": removed, "count": len(removed)}, http.StatusOK
	case "agent_policy_get":
		id := firstString(args, "agent_id", "server_id")
		if id == "" {
			return map[string]any{"error": "agent_id is required"}, http.StatusBadRequest
		}
		if s.agents[id] == nil {
			return map[string]any{"error": "agent not found", "agent_id": id}, http.StatusNotFound
		}
		return map[string]any{"agent_id": id, "policy": s.agentPolicies[id]}, http.StatusOK
	case "agent_policy_set":
		id := firstString(args, "agent_id", "server_id")
		if id == "" {
			return map[string]any{"error": "agent_id is required"}, http.StatusBadRequest
		}
		if s.agents[id] == nil {
			return map[string]any{"error": "agent not found", "agent_id": id}, http.StatusNotFound
		}
		policy := s.agentPolicies[id]
		if v, ok := args["protected"].(bool); ok {
			policy.Protected = v
		}
		if v, ok := args["never_delete"].(bool); ok {
			policy.NeverDelete = v
		}
		if _, ok := args["retention_days"]; ok {
			days := intFromAny(args["retention_days"])
			if days < 0 || days > 3650 {
				return map[string]any{"error": "retention_days must be 0..3650"}, http.StatusBadRequest
			}
			policy.RetentionDays = days
		}
		s.agentPolicies[id] = policy
		s.addAuditLocked("agent_cleanup_policy_changed", map[string]any{"actor": s.actorForRequest(r), "agent_id": id, "policy": policy})
		if err := s.saveRegistryStateLocked(); err != nil {
			return map[string]any{"error": "failed to persist policy"}, http.StatusInternalServerError
		}
		return map[string]any{"ok": true, "agent_id": id, "policy": policy}, http.StatusOK
	case "agent_tombstones":
		return map[string]any{"tombstones": append([]agentTombstone(nil), s.tombstones...)}, http.StatusOK
	case "hub_status", "status":
		awaiting := 0
		for _, agent := range s.agents {
			if agent != nil && agent.Status == "awaiting_approval" {
				awaiting++
			}
		}
		out := map[string]any{"ok": true, "servers": len(s.agents), "awaiting_approval": awaiting, "relay_jobs": len(s.relayJobs), "shell_jobs": len(s.shellJobs)}
		if hint := hubLogsHint(os.Getenv); hint != "" {
			out["logs"] = hint
		}
		return out, http.StatusOK
	case "demo":
		return map[string]any{
			"status":        "ok",
			"connection":    map[string]any{"hub_url": s.origin(r), "mcp_endpoint": s.origin(r) + "/mcp"},
			"build_version": BuildVersion,
			"access_mode":   requestAccessMode(r),
			"capabilities":  []string{"mcp", "read_only_demo"},
			"message":       "Bez Hands safe demo is ready; no command or credential access was used.",
		}, http.StatusOK
	default:
		return map[string]any{"error": "unsupported hub tool", "tool": name, "arguments": args}, http.StatusBadRequest
	}
}

func canonicalShellQueueName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "server01", "home-assistant":
		return "haos"
	default:
		return strings.TrimSpace(name)
	}
}

func (s *Server) callShellTool(target, toolName string, args map[string]any, background bool, timeout time.Duration) map[string]any {
	return s.callShellToolWithTrace(target, toolName, args, background, timeout, "")
}

func (s *Server) callShellToolWithTrace(target, toolName string, args map[string]any, background bool, timeout time.Duration, traceID string) map[string]any {
	return s.callShellToolWithTraceParent(target, toolName, args, background, timeout, traceID, "")
}

func (s *Server) callShellToolWithTraceParent(target, toolName string, args map[string]any, background bool, timeout time.Duration, traceID, traceParent string) map[string]any {
	return s.callShellToolWithTraceParentAndSecrets(target, toolName, args, background, timeout, traceID, traceParent, nil)
}

func (s *Server) callShellToolWithTraceParentAndSecrets(target, toolName string, args map[string]any, background bool, timeout time.Duration, traceID, traceParent string, secretValues []string, requestKeys ...string) map[string]any {
	return s.callShellToolWithFilesystemACL(target, toolName, args, background, timeout, traceID, traceParent, secretValues, nil, requestKeys...)
}

func (s *Server) callShellToolWithFilesystemACL(target, toolName string, args map[string]any, background bool, timeout time.Duration, traceID, traceParent string, secretValues []string, filesystemACL *filesystemACLPolicy, requestKeys ...string) map[string]any {
	return s.callShellToolWithFilesystemACLForRequest(nil, target, toolName, args, background, timeout, traceID, traceParent, secretValues, filesystemACL, requestKeys...)
}

func (s *Server) callShellToolWithFilesystemACLForRequest(r *http.Request, target, toolName string, args map[string]any, background bool, timeout time.Duration, traceID, traceParent string, secretValues []string, filesystemACL *filesystemACLPolicy, requestKeys ...string) map[string]any {
	return s.callShellToolWithReceiptTargetForRequest(r, target, target, toolName, args, background, timeout, traceID, traceParent, secretValues, filesystemACL, requestKeys...)
}

func (s *Server) callShellToolWithReceiptTargetForRequest(r *http.Request, target, receiptTarget, toolName string, args map[string]any, background bool, timeout time.Duration, traceID, traceParent string, secretValues []string, filesystemACL *filesystemACLPolicy, requestKeys ...string) map[string]any {
	server := canonicalShellQueueName(strings.TrimPrefix(target, "shell:"))
	if strings.HasPrefix(target, "file:") {
		server = canonicalShellQueueName(strings.TrimPrefix(target, "file:"))
	}
	if strings.HasPrefix(target, "control:") {
		server = canonicalShellQueueName(strings.TrimPrefix(target, "control:"))
	}
	if s.memberQuorumHubs.Current() != "" && !offlineShellMCP(r) {
		return unavailableExecutorQueue("submit new work to the quorum Hub")
	}
	if s.quorumNode != nil {
		ctx := context.Background()
		if r != nil {
			ctx = r.Context()
		}
		if _, err := s.quorumExecutorUsesLeaderQueue(ctx, "shell:"+server); err != nil {
			return unavailableExecutorQueue(err.Error())
		}
	}
	if toolName == "" {
		return map[string]any{"server_id": target, "status": "failed", "error": "missing tool name"}
	}
	if toolName == "shell_exec" {
		if _, hasStdin := args["stdin"]; hasStdin {
			// Older agents silently discard unknown stdin fields. Refuse before
			// queuing instead of claiming a source script ran successfully.
			s.mu.Lock()
			agent := s.agents["shell:"+server]
			build := 0
			if agent != nil {
				build = intFromAny(agent.Meta["build_version"])
			}
			s.mu.Unlock()
			if build < 1074 {
				return map[string]any{"server_id": target, "status": "failed", "error": "stdin requires ShellMCP build 1074 or newer on the target host"}
			}
		}
	}
	var binding nativeOperationSequenceBinding
	var sequenced bool
	if r != nil {
		binding, sequenced = r.Context().Value(nativeOperationSequenceKey{}).(nativeOperationSequenceBinding)
	}
	push := binding.admissionSelector != "" && s.originalSenders[server] != nil
	if !background {
		// Synchronous callers must not spend their whole tool timeout queued
		// behind a shell that stopped polling: its queue has no reader, so
		// the job cannot start. Background submissions keep the durable
		// queue behaviour for shells that may return.
		if agent := s.shellQueueAgentState(target); agent != nil {
			switch strings.ToLower(agent.Status) {
			case "stale", "offline", "failed":
				if push {
					break // The authenticated service does not depend on a live poll.
				}
				fallthrough
			case "disabled", "awaiting_approval":
				return map[string]any{"server_id": target, "status": "failed",
					"error": "shell agent " + target + " is " + agent.Status + " and has no active queue poller; retry when the host returns"}
			}
		}
	}
	id, createdAt := s.newOwnerTaskID(s.localReadbackOwnerID())
	if binding.admissionSelector == "" {
		id = id[:len(id)-8] + historySuffix(server)
	} else if s.taskStatePath() == "" || strings.HasSuffix(id, historySuffix(server)) {
		return sequenceExecutorRefusal()
	}
	// Only the Hub can authorize poll-only dispatch for an exact, admitted managed child.
	pollOnly := false
	if toolName == "mcp_call" {
		args = cloneMap(args)
		delete(args, "_child_task_poll_only")
		if ref := firstString(args, "ref"); ref != "" && receiptTarget == "mcp:shell:"+server+":"+ref && firstString(args, "_connection_scope") != "" && AccessProfileIDFromRequest(r) != "" {
			s.mu.Lock()
			child, ok := s.exposedAgentByIDLocked(receiptTarget)
			s.mu.Unlock()
			pollOnly = ok && child.Meta["child_task_poll_only"] == true && firstString(child.Meta, "owner_profile_id") == AccessProfileIDFromRequest(r)
		}
		if pollOnly {
			args["_child_task_poll_only"] = true
		}
	}
	job := &shellJob{ID: id, Server: server, ChildTaskPollOnly: pollOnly, ReceiptTarget: receiptTarget, Caller: taskCallerFromRequest(r), TraceID: traceID, TraceParent: traceParent, ToolName: toolName, Arguments: cloneMap(args), DisplayCmd: shellMarkDisplayCmd(shellMarkDisplayFromRequest(r)), DisplayArguments: shellMarkDisplayFromRequest(r), SecretValues: append([]string(nil), secretValues...), callRequest: callRequestFrom(r), VaultUse: s.snapshotVaultUse(r), echoLabels: requestEchoLabels(r), FilesystemACL: filesystemACL, CreatedAt: createdAt, Status: "queued"}
	if job.FilesystemACL != nil {
		job.FilesystemACL = cloneFilesystemACLPolicy(job.FilesystemACL)
		job.FilesystemACL.JobID = job.ID
		job.FilesystemACL.ArgumentsSHA256, _ = filesystemACLArgumentsDigest(job.Arguments)
		if job.Caller != nil && job.FilesystemACL.Version == fullInspectionACLVersion {
			job.Caller.FullInspection = true
		}
	}
	if toolName == "mcp_call" {
		job.ClientMeta = clientMetaFromRequest(r)
	}
	if toolName == "shell_exec" {
		if err := validateShellExecArguments(args); err != nil {
			return map[string]any{"server_id": target, "status": "failed", "error": err.Error()}
		}
		if err := validateShellQueueEnvironment(args["env"]); err != nil {
			return map[string]any{"server_id": target, "status": "failed", "error": err.Error()}
		}
		job.Cmd = firstString(args, "cmd", "command")
		job.Cwd = firstString(args, "cwd")
		job.Timeout = intFromAny(args["timeout"])
		job.Env = mapValue(args["env"])
	}
	if len(requestKeys) > 0 {
		job.RequestKey = requestKeys[0]
	}
	if r != nil {
		job.ClientKey, job.ClientOperation = r.Context().Value(clientOperationKey{}).(string)
	}
	if !sequenced && background && job.ClientOperation && job.RequestKey != "" && toolName == "shell_exec" && r.URL.Path == "/mcp-relay/call" {
		if original := s.completedRelayJob(r, target, job); original != nil {
			return shellJobResponse(original)
		}
	}
	// A member polls only the coordinator. Read MeshD outside the task and membership locks.
	if s.ordered != nil && s.quorumNode == nil && s.ordered.id != "" {
		s.mu.Lock()
		local := s.localExecutors["shell:"+server] != nil
		member, enrollmentErr := s.executorEnrollmentLocked("shell:" + server)
		s.mu.Unlock()
		if !local && enrollmentErr != nil {
			return unavailableExecutorQueue(enrollmentErr.Error())
		}
		if !local && member != nil && !s.ordered.coordinator() {
			return unavailableExecutorQueue("ordered writer changed before queue admission")
		}
	}
	s.mu.Lock()
	attach := r != nil && r.Context().Value(adminMCPAttachKey{}) != nil
	if attach {
		if state, status := s.adminMCPMachineStateLocked("shell:" + server); status != http.StatusOK {
			s.mu.Unlock()
			return map[string]any{"status": "failed", "error": state}
		}
	}
	owner, err := s.ensureTaskOwnerLocked()
	if err != nil {
		s.mu.Unlock()
		return taskEnqueueFailure(err)
	}
	job.OwnerID = owner
	job.MachineID = s.taskMachineIdentityLocked(target)
	if r != nil {
		if expected, ok := r.Context().Value(taskOutputMachineKey{}).(string); ok && (expected == "" || expected != job.MachineID) {
			s.mu.Unlock()
			return map[string]any{"status": "failed", "error": map[string]any{"code": "task_machine_identity_changed", "message": "original task machine changed before output read"}, "executed": false}
		}
	}
	if err := s.fenceLocalShellHandoffLocked(r, target, job); err != nil {
		s.mu.Unlock()
		return unavailableExecutorQueue(err.Error())
	}
	// Freeze enrollment through queue publication, including the durable
	// mutation. Any earlier verification is only preliminary.
	if sequenced {
		s.membershipMu.Lock()
		current := s.sequenceExecutorIdentityBothLocked(target, job.MachineID)
		if current == "" || binding.machine != current || binding.target != target || binding.operation != job.RequestKey || !s.sequenceAdmissionBindings.matches(binding.admissionSelector, target, current, job.Caller) ||
			binding.admissionSelector != "" && !s.prepareSignedOfferBothLocked(binding, job) {
			s.membershipMu.Unlock()
			s.mu.Unlock()
			return sequenceExecutorRefusal()
		}
		job.sequenceAdmissionSelector = binding.admissionSelector
		job.originalPush = push
		if job.originalPush && s.originalSenders[server].route.Executor != binding.signed.executor {
			s.membershipMu.Unlock()
			s.mu.Unlock()
			return sequenceExecutorRefusal()
		}
	}
	var fenced bool
	var releaseMember func()
	if sequenced {
		fenced = s.orderedMemberAdmissionFencedBothLocked("shell:" + server)
		releaseMember = s.membershipMu.Unlock
	} else {
		fenced, releaseMember = s.lockOrderedMemberAdmissionLocked("shell:" + server)
	}
	if fenced {
		releaseMember()
		s.mu.Unlock()
		failure := unavailableExecutorQueue(nodeDrainRetryDetail)
		failure["detail"] = nodeDrainRetryDetail
		failure["executed"] = false
		return failure
	}
	change := s.beginTaskMutationLocked(job.ID)
	s.shellJobs[job.ID] = job
	fields := map[string]any{"server": server, "job_id": job.ID}
	if traceID != "" {
		fields["trace_id"] = traceID
	}
	if traceParent != "" {
		fields["traceparent"] = traceParent
	}
	s.addAuditLocked("shell_enqueue", fields)
	if err := change.commit(); err != nil {
		releaseMember()
		s.mu.Unlock()
		return taskEnqueueFailure(err)
	}
	s.shellQueues[server] = append(s.shellQueues[server], job.ID)
	releaseMember()
	s.recordVaultUsesLocked(r, job.ID)
	if job.originalPush {
		s.startOriginalSenderLocked(server)
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	if background {
		response := map[string]any{"server_id": target, "status": "running", "background": true, "job_id": job.ID, "task_id": job.ID, "message": "shell job queued"}
		if traceID != "" {
			response["trace_id"] = traceID
		}
		if traceParent != "" {
			response["traceparent"] = traceParent
		}
		return response
	}
	deadline := time.Now().Add(timeout)
	stream, seen := progressStreamOf(r), 0
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if err := s.refreshTaskRecordsLocked(job.ID); err != nil {
			return taskPersistenceFailure(err)
		}
		j := s.shellJobs[job.ID]
		if j.Status == "completed" || j.Status == "failed" || j.Status == "cancelled" {
			return shellJobResponse(j)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if attach && j.Status == "queued" {
				change := s.beginTaskMutationLocked(job.ID)
				s.cancelTaskLocked(job.ID)
				if err := change.commit(); err != nil {
					return taskPersistenceFailure(err)
				}
				return shellJobResponse(j)
			}
			return s.withPartialText(map[string]any{"server_id": target, "status": "running", "background": true, "job_id": job.ID, "task_id": job.ID, "message": "shell job is still running"}, job.ID)
		}
		if stream != nil && s.partials.has(job.ID, seen) {
			// The client may read slowly. What happened meanwhile is looked at
			// again before the wait: its signal has already passed.
			s.mu.Unlock()
			seen = s.forwardPartial(r, job.ID, seen)
			s.mu.Lock()
			continue
		}
		waitCond(s.cond, minDuration(remaining, 500*time.Millisecond))
	}
}

// shellQueueAgentState reads the live registration of a queue-owning agent
// (shell:/file:/control:) for fail-fast admission decisions.
func (s *Server) shellQueueAgentState(target string) *Agent {
	if target == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.agents[target]; a != nil {
		cp := *a
		return &cp
	}
	return nil
}

func bezhookEnabled(value string) bool {
	return !strings.EqualFold(strings.TrimSpace(value), "false")
}

func (s *Server) hubTools() []map[string]any {
	tools := hubTools()
	if bezhookEnabled(s.cfg.BezHookEnabled) {
		return tools
	}
	filtered := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		if firstString(tool, "name") != exposeToolName {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func hubTools() []map[string]any {
	tools := []map[string]any{
		publishPortDefinition(),
		{"name": "discover", "description": "Find hosts and children by name/ref. Query password, secret or API key for secret_request. Setup help: control:hub control_catalog(section=deployment).", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}, "status": map[string]any{"type": "string"}, "detail": toolOutputDetailSchema(), "client": connectorClientSchema()}}},
		searchToolDefinition(),
		{"name": "schema", "description": "Read the exact input schema for one named target tool, or compact target tool summaries. Use search for MCP tool catalog discovery.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"target": map[string]any{"type": "string"}, "tool": map[string]any{"type": "string"}, "detail": toolOutputDetailSchema()}, "required": []string{"target"}, "additionalProperties": false}, "annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}},
		{
			"name":         "resource_receipt",
			"description":  "Read one Bez Hands MCP resource and return a metadata-only URI, MIME, byte-size, SHA-256, content-count receipt.",
			"inputSchema":  resourceReceiptInputSchema(),
			"outputSchema": resourceReceiptOutputSchema(),
			"annotations":  map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
		},
		{"name": "pending", "description": "List devices waiting for approval (server_id, name, OS, fingerprint). Approve one with approve_pending_server.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"name": "approve_pending_server", "description": "Approve a device waiting for enrollment; server_id is the exact shell:<name> from pending. Only on the user's explicit request.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"server_id": map[string]any{"type": "string", "description": "Exact shell:<name> returned by pending"}}, "required": []string{"server_id"}, "additionalProperties": false}},
		{"name": "fleetExec", "description": "Run one shell command across multiple ShellMCP targets; returns one parent task. Use approval_ids for per-target approvals.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"servers": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "cmd": map[string]any{"type": "string"}, "cwd": map[string]any{"type": []string{"string", "null"}}, "timeout": map[string]any{"type": []string{"integer", "null"}}, "approval_ids": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}, "idempotency_key": map[string]any{"type": "string", "minLength": 1, "maxLength": idempotencyKeyMax}}, "required": []string{"cmd"}, "additionalProperties": false}},
		fleetTransferToolDefinition(),
		fileShareToolDefinition(),
		exposeToolDefinition(),
		{"name": "status", "description": "Return Hub status and where its logs are (journal namespace command)", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"name": "settings_schema", "description": "Describe the unified typed Hub settings registry", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"name": "settings_get", "description": "Read persisted Hub settings", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"name": "settings_set", "description": "Update one or more persisted Hub settings", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"settings": map[string]any{"type": "object", "additionalProperties": true}, "expected_revision": map[string]any{"type": "integer", "minimum": 0}}, "required": []string{"settings"}, "additionalProperties": false}},
		{"name": "settings_history", "description": "List persisted Hub settings revisions", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"name": "settings_rollback", "description": "Rollback Hub settings to a prior revision", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"revision": map[string]any{"type": "integer", "minimum": 1}, "expected_revision": map[string]any{"type": "integer", "minimum": 0}}, "required": []string{"revision"}, "additionalProperties": false}},
		{"name": "stale_cleanup_preview", "description": "Preview stale MCP cleanup candidates and protection reasons", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"name": "stale_cleanup_run", "description": "Remove stale registrations and keep history/tombstones. Optional exact agent_ids bypass retention age only; protected, live and unfinished executors are never removed.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"agent_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": 100}}, "additionalProperties": false}},
		{"name": "agent_policy_get", "description": "Read cleanup protection/retention policy for one agent", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"agent_id": map[string]any{"type": "string"}}, "required": []string{"agent_id"}, "additionalProperties": false}},
		{"name": "agent_policy_set", "description": "Set cleanup protection/retention policy for one agent", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"agent_id": map[string]any{"type": "string"}, "protected": map[string]any{"type": "boolean"}, "never_delete": map[string]any{"type": "boolean"}, "retention_days": map[string]any{"type": "integer", "minimum": 0, "maximum": 3650}}, "required": []string{"agent_id"}, "additionalProperties": false}},
		{"name": "agent_tombstones", "description": "List safe tombstones for auto/manually removed MCP agents", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{"name": "diagnose", "description": "Return one bounded self-diagnostic snapshot for Hub, standby, agents, jobs, settings and cleanup", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{
			"name":         "ro",
			"title":        "Read only code",
			"description":  "Read-only JavaScript sandbox. Write an async code body that calls await mcp.call(target, tool, args) for reads such as list_directory, search, status or pending. Shell commands, writes and indexing are refused. Filter inside the code and return only what you need; output is size-limited. The read-only ceiling applies to every nested call.",
			"inputSchema":  readonlyExecInputSchema(),
			"outputSchema": codeModeOutputSchema(),
			"annotations":  map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
		},
		{
			"name":         "exec",
			"title":        "Think in Code",
			"description":  "Typed MCP tool runner. Prefer search({query,limit}).items (legacy .results remains), then await tools[\"<exact target>\"].tool(args); short aliases work only if unique. " + shellHelperDescription + " For shell use native argv without Bash. For multiline Python/Ruby/Node use mcp.shell(target,[interpreter,\"-\"],{stdin:source}) or file_editor.create followed by argv; never nest code inside shell quotes, heredocs or base64. Raw cmd strings remain for intentional shell syntax. For long work await mcp.tasks.start(target,tool,args), then get/wait/cancel/update by task ID, never resubmit for polling. Tool calls are returned separately with no secret arguments; verbose:true enables diagnostics. Existing mcp.call/files and all profile, approval and read-only rules remain enforced.",
			"inputSchema":  codeModeInputSchema(),
			"outputSchema": codeModeOutputSchema(),
			"annotations":  map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": true},
		},
	}
	tools = append(tools, jobToolDefinition(nil, nil), expandToolDefinition(nil, nil), callsRecentToolDefinition())
	return instructionAwareFacadeTools(append(append(append(tools, accessProfileTool(), instructionSetTool()), accessClientTools()...), secretHubTools()...))
}

func shellTools() []map[string]any {
	return append([]map[string]any{
		{"name": "shell_exec", "description": "Run exactly one of cmd (shell source) or argv (direct executable and literal arguments, without Bash parsing) on this ShellMCP host. Use run_as_user=root only when intentionally privileged; the paired file:<host> target handles file operations.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string", "description": "Legacy shell source"}, "command": map[string]any{"type": "string", "description": "Legacy Hub queue alias for cmd"}, "argv": map[string]any{"type": "array", "minItems": 1, "maxItems": 256, "items": map[string]any{"type": "string"}, "description": "Direct program and literal arguments, no Bash expansion; only on native local ShellMCP agents"}, "stdin": map[string]any{"type": "string", "description": "Multiline source/data sent as process stdin, not placed in shell command; max 1048576 UTF-8 bytes, requires ShellMCP build 1074+; send larger data with file_share. Prefer argv=[python3,-], stdin=<source>; for Docker use exec -i. No nested quoting, heredoc or base64."}, "cwd": map[string]any{"type": []string{"string", "null"}}, "timeout": map[string]any{"type": []string{"integer", "null"}, "description": "Command timeout in seconds; pass 15 for a 15-second timeout. Omit or use null for the executor default."}, "run_as_user": map[string]any{"type": []string{"string", "null"}, "description": "Use root only when intentional"}, "secret_env": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Map environment names to opaque secret_ref values"}}, "oneOf": []any{map[string]any{"required": []string{"cmd"}}, map[string]any{"required": []string{"argv"}}, map[string]any{"required": []string{"command"}}}}},
	}, childMCPToolDefinitions()...)
}

// childMCPToolDefinitions are the tools a ShellMCP host exposes for the child
// MCP servers it hosts. They are published on the shell target and on the
// paired control target, so a model can discover and call a child MCP without
// guessing a second routing convention.
func childMCPToolDefinitions() []map[string]any {
	return []map[string]any{
		{"name": "mcp_manage", "description": "Add, inspect or remove child MCP servers on this host. Add stdio: {action:'upsert', config:{ref, command, args}}. Add remote: {action:'upsert', config:{ref, url}} plus oauth:true for an OAuth server, then {action:'oauth_start', ref} returns authorization_url that a human can open on any device (the callback returns through this Hub); {action:'oauth_state', ref} shows progress. Use the child with mcp_tools {ref} / mcp_call {ref,name,arguments} here or target mcp:shell:<host>:<ref>.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"expected_revision": map[string]any{"type": "string", "pattern": "^(absent|[0-9a-f]{64})$", "description": "upsert/remove only: absent requires a missing ref; otherwise use config_revision from list/config/status. Omit for an unconditional legacy write."}, "action": map[string]any{"type": "string", "enum": []string{"list", "upsert", "remove", "enable", "disable", "restart", "status", "config", "oauth_start", "oauth_state", "oauth_complete"}}, "ref": map[string]any{"type": []string{"string", "null"}}, "config": map[string]any{"type": []string{"object", "null"}, "additionalProperties": true, "description": "upsert: stdio {ref, command, args?, env?} or remote {ref, url, oauth?:true, headers?}; transport is inferred"}, "redirect_uri": map[string]any{"type": "string"}, "state": map[string]any{"type": "string"}, "code": map[string]any{"type": "string"}, "error": map[string]any{"type": "string"}}, "required": []string{"action"}, "additionalProperties": false}},
		{"name": "mcp_tools", "description": "Read tools/list for one configured child MCP. Use the ref returned by mcp_manage.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"ref": map[string]any{"type": "string"}, "_connection_scope": map[string]any{"type": "string"}, "_connection_instance": map[string]any{"type": "string"}, "_connection_expires_at": map[string]any{"type": "integer"}}, "required": []string{"ref"}, "additionalProperties": false}},
		{"name": "mcp_call", "description": "Call a named tool on a child MCP hosted by this node.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"ref": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "arguments": map[string]any{"type": "object", "additionalProperties": true}, "_connection_scope": map[string]any{"type": "string"}, "_connection_instance": map[string]any{"type": "string"}, "_connection_expires_at": map[string]any{"type": "integer"}}, "required": []string{"ref", "name"}, "additionalProperties": false}},
		{"name": "mcp_connection_close", "description": "Close one owned child MCP connection partition.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"ref": map[string]any{"type": "string"}, "_connection_scope": map[string]any{"type": "string"}, "_connection_instance": map[string]any{"type": "string"}, "_connection_expires_at": map[string]any{"type": "integer"}}, "required": []string{"ref", "_connection_scope", "_connection_instance"}, "additionalProperties": false}},
		{"name": "mcp_request", "description": "Forward a supported resource or prompt request to a child MCP.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"ref": map[string]any{"type": "string"}, "_connection_scope": map[string]any{"type": "string"}, "_connection_instance": map[string]any{"type": "string"}, "_connection_expires_at": map[string]any{"type": "integer"}, "method": map[string]any{"type": "string", "enum": []string{"resources/list", "resources/templates/list", "resources/read", "prompts/list", "prompts/get", "completion/complete"}}, "params": map[string]any{"type": "object", "additionalProperties": true}}, "required": []string{"ref", "method"}, "additionalProperties": false}},
	}
}

func controlToolNames() []string {
	return []string{"control_catalog", "mcp_manage", "mcp_tools", "mcp_call", "mcp_connection_close", "mcp_request"}
}

func controlTools(target string) []map[string]any {
	if target == "control:hub" {
		allowed := map[string]bool{"settings_schema": true, "settings_get": true, "settings_set": true, "settings_history": true, "settings_rollback": true, "handover_status": true, "handover_start": true, "diagnose": true, "webhook_routes_list": true, "webhook_route_create": true, "webhook_route_replace": true, "webhook_route_delete": true, "webhook_job_get": true}
		out := []map[string]any{}
		for _, tool := range hubTools() {
			if allowed[firstString(tool, "name")] {
				out = append(out, tool)
			}
		}
		out = append(out, controlCatalogToolDefinition())
		return out
	}
	return append([]map[string]any{controlCatalogToolDefinition()}, childMCPToolDefinitions()...)
}

func searchToolDefinition() map[string]any {
	return map[string]any{"name": "search", "title": "Search MCP tools", "description": "Search caller-visible MCP tool names, descriptions, schemas and control settings; this searches the tool catalog. With kind=machine it searches machines instead: every enrolled target in all states (online, stale, offline, failed, awaiting_approval) matched by registry name, label, aliases, hostname, URL/IP and tags, returning one card per machine. When a project path is known, use local rg for file or content search; use GrepMesh search or find_paths for unknown locations or cross-host search, then read_text for the exact result. Returns matching schemas and short JavaScript call hints. Covers the hub and the MCP servers nested on every online host. For a server name use discover({query:name}). Incomplete coverage identifies missing catalogs; scope search to the returned target. Hosts that are offline are listed in coverage.unreachable and do not make the result incomplete.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string", "minLength": 1, "maxLength": 256}, "kind": map[string]any{"type": "string", "enum": []string{"tool", "machine"}, "default": "tool"}, "status": map[string]any{"type": "string"}, "target": map[string]any{"type": "string"}, "detail": map[string]any{"type": "string", "enum": []string{"compact", "full"}, "default": "compact"}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 20}}, "required": []string{"query"}, "additionalProperties": false}, "annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}}
}

func fileTools() []map[string]any {
	return []map[string]any{
		fileTransferToolDefinition(),
		{"name": "system_inspect", "description": "Read bounded redacted files/directories without shell commands. On a system-mode installation this paired file target runs through the privileged ShellMCP runtime and can inspect root-owned configuration while preserving redaction boundaries.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"read_file", "list_directory"}}, "path": map[string]any{"type": "string"}, "max_bytes": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": 67108864}}, "required": []string{"action", "path"}, "additionalProperties": false}},
		{"name": "file_editor", "description": "Primary text file tool. view returns bounded current text with N:hhhh line ids; str_replace changes exact text and on no/multiple match returns current candidate text with fresh N:hhhh line ids so retry needs no reread. batch_edit applies several line-id edits atomically and rejects the whole batch if any id is stale. Successful edits return a compact diff with fresh ids. create/delete are supported. Existing ownership/mode are preserved; privileged system-mode file targets can edit root-owned files without shell/sed/python.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"view", "create", "str_replace", "batch_edit", "delete"}}, "path": map[string]any{"type": "string"}, "content": map[string]any{"type": []string{"string", "null"}}, "old_text": map[string]any{"type": []string{"string", "null"}}, "new_text": map[string]any{"type": []string{"string", "null"}}, "replace_all": map[string]any{"type": "boolean", "default": false}, "raw": map[string]any{"type": "boolean", "default": false, "description": "view: exact selected bytes, original newline endings and line IDs"}, "start_line": map[string]any{"type": []string{"integer", "null"}, "minimum": 1}, "end_line": map[string]any{"type": []string{"integer", "null"}, "minimum": 1}, "max_bytes": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": 67108864}, "operations": map[string]any{"type": []string{"array", "null"}, "maxItems": 50, "items": map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"replace", "insert"}}, "start": map[string]any{}, "end": map[string]any{}, "content": map[string]any{"type": "string"}}, "required": []string{"action", "start", "content"}, "additionalProperties": false}}}, "required": []string{"action", "path"}, "additionalProperties": false}},
		{"name": "file_checkpoint", "description": "Explicit durable filesystem checkpoints using SHA-256 content-addressed gzip storage and manifests. create snapshots files/directories; diff compares to live state; restore automatically creates a restore-safety checkpoint first, so rollback is itself reversible. Use checkpoints at meaningful boundaries, not before every edit. Privileged system-mode file targets preserve owner/group/mode for system files.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"create", "list", "diff", "restore", "delete", "cleanup", "gc"}, "default": "create"}, "path": map[string]any{"type": []string{"string", "null"}}, "paths": map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"}}, "checkpoint_id": map[string]any{"type": []string{"string", "null"}}, "name": map[string]any{"type": []string{"string", "null"}}, "ttl_days": map[string]any{"type": []string{"integer", "null"}, "minimum": 0, "default": 30}, "limit": map[string]any{"type": []string{"integer", "null"}, "minimum": 1}, "max_age_days": map[string]any{"type": []string{"integer", "null"}, "minimum": 0}}, "additionalProperties": false}},
		{"name": "file_backup", "description": "Legacy compatibility backup/restore tool. Prefer file_checkpoint for durable restore points and file_editor for normal edits; do not create a backup before every edit.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"backup", "list", "cleanup", "restore"}, "default": "backup"}, "path": map[string]any{"type": []string{"string", "null"}}, "backup_id": map[string]any{"type": []string{"string", "null"}}, "ttl_days": map[string]any{"type": []string{"integer", "null"}, "default": 30}, "label": map[string]any{"type": []string{"string", "null"}}, "use_sudo": map[string]any{"type": "boolean", "default": false}, "overwrite": map[string]any{"type": "boolean", "default": false}, "limit": map[string]any{"type": []string{"integer", "null"}}, "max_age_days": map[string]any{"type": []string{"integer", "null"}}}, "additionalProperties": false}},
	}
}

func fileToolAllowed(name string) bool {
	switch name {
	case "system_inspect", "file_editor", "file_transfer", "file_checkpoint", "file_backup":
		return true
	default:
		return false
	}
}

func supportsPairedFileTarget(shell Agent) bool {
	if !strings.HasPrefix(shell.AgentID, "shell:") {
		return false
	}
	// Build 194 introduced the paired file contract. Keep the virtual target
	// absent for older transports so discovery never advertises dead tools.
	return intFromAny(shell.Meta["build_version"]) >= 194 || intFromAny(shell.Meta["file_transfer_version"]) >= 1
}

func fileAgentForShell(shell Agent) Agent {
	host := strings.TrimPrefix(shell.AgentID, "shell:")
	meta := map[string]any{"backing_server_id": shell.AgentID, "paired": true, "file_transfer_version": shell.Meta["file_transfer_version"], "file_stream_version": shell.Meta["file_stream_version"]}
	return Agent{AgentID: "file:" + host, Name: "Files: " + host, Kind: "virtual_file", Transport: shell.Transport, Status: shell.Status, LastSeen: shell.LastSeen, Capabilities: []string{"files", "checkpoints"}, Meta: meta}
}

func controlAgentForShell(shell Agent) Agent {
	host := strings.TrimPrefix(shell.AgentID, "shell:")
	meta := map[string]any{"backing_server_id": shell.AgentID, "management": "ShellMCP child MCP lifecycle"}
	return Agent{AgentID: "control:" + host, Name: "Control: " + host, Kind: "virtual_control", Transport: shell.Transport, Status: shell.Status, LastSeen: shell.LastSeen, Capabilities: []string{"node_control", "child_mcp_management"}, Meta: meta}
}

func (s *Server) tasksEndpoint(w http.ResponseWriter, r *http.Request) {
	trim := strings.TrimPrefix(r.URL.Path, "/tasks/")
	parts := strings.Split(strings.Trim(trim, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "missing server"})
		return
	}
	srv, _ := url.PathUnescape(parts[0])
	if len(parts) == 1 && r.Method == http.MethodGet {
		limit, offset := 200, 0
		for key, dest := range map[string]*int{"limit": &limit, "offset": &offset} {
			if raw := r.URL.Query().Get(key); raw != "" {
				n, err := strconv.Atoi(raw)
				if err != nil || n < 0 || (key == "limit" && (n < 1 || n > 500)) {
					writeJSON(w, 400, map[string]any{"detail": "invalid tasks pagination"})
					return
				}
				*dest = n
			}
		}
		s.mu.Lock()
		response, err := s.shellTaskPageLocked(srv, offset, limit)
		s.mu.Unlock()
		if err != nil {
			writeJSON(w, 503, taskPersistenceFailure(err))
			return
		}
		writeJSON(w, http.StatusOK, response)
		return
	}

	if len(parts) >= 2 {
		tid, _ := url.PathUnescape(parts[1])
		if len(parts) == 2 && r.Method == http.MethodGet {
			s.mu.Lock()
			if err := s.refreshTaskRecordsLocked(tid); err != nil {
				s.mu.Unlock()
				writeJSON(w, 503, taskPersistenceFailure(err))
				return
			}
			j := s.shellJobs[tid]
			if j == nil || j.Server != srv {
				s.mu.Unlock()
				writeJSON(w, http.StatusNotFound, map[string]any{"detail": "task not found"})
				return
			}
			resp := s.shellJobView(j)
			if r.URL.Query().Get("ack") == "1" || r.URL.Query().Get("ack") == "true" {
				delete(s.shellJobs, tid)
			}
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, resp)
			return
		}
		if len(parts) == 3 && parts[2] == "ack" && r.Method == http.MethodPost {
			s.mu.Lock()
			_, existed := s.shellJobs[tid]
			delete(s.shellJobs, tid)
			s.mu.Unlock()
			status := "not_found"
			if existed {
				status = "acknowledged"
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": status, "server": srv, "task_id": tid})
			return
		}
		if len(parts) == 3 && parts[2] == "edit" && r.Method == http.MethodPost {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "unsupported_in_go_hub_yet", "server": srv, "task_id": tid})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"detail": "not found"})
}

func (s *Server) adminSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		settings := s.hubSettingsLocked()
		revision := s.settingsRevision
		effectivePoll := int(s.shellQueuePollMaxLocked() / time.Second)
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"settings": settings, "revision": revision, "schema": hubSettingsSchema(), "shell_queue_long_poll_effective_seconds": effectivePoll})
	case http.MethodPut, http.MethodPost:
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
			return
		}
		args := map[string]any{"settings": req}
		if _, wrapped := req["settings"]; wrapped {
			args = req
		}
		result, status := s.callHubToolForRequest(nonAgentWorkflow(r), "settings_set", args)
		writeJSON(w, status, result)
	default:
		w.Header().Set("Allow", "GET, PUT, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
	}
}

func (s *Server) adminSettingsHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	result, status := s.callHubToolForRequest(r, "settings_history", map[string]any{})
	writeJSON(w, status, result)
}
func (s *Server) adminSettingsRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
		return
	}
	result, status := s.callHubToolForRequest(nonAgentWorkflow(r), "settings_rollback", req)
	writeJSON(w, status, result)
}
func (s *Server) adminRegistryMaintenance(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		result, status := s.callHubToolForRequest(r, "stale_cleanup_preview", map[string]any{})
		writeJSON(w, status, result)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid json"})
		return
	}
	action := firstString(req, "action")
	var tool string
	switch action {
	case "stage_executor_rebind", "cancel_executor_rebind":
		s.adminShellExecutorRebind(w, r, action, req)
		return
	case "cleanup":
		tool = "stale_cleanup_run"
	case "policy_get":
		tool = "agent_policy_get"
	case "policy_set":
		tool = "agent_policy_set"
	case "tombstones":
		tool = "agent_tombstones"
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "unknown action"})
		return
	}
	delete(req, "action")
	result, status := s.callHubToolForRequest(nonAgentWorkflow(r), tool, req)
	writeJSON(w, status, result)
}

func (s *Server) adminDiagnose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, s.diagnoseHub())
}
func (s *Server) adminHandover(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"state": readHubHandoverState()})
		return
	}
	if r.Method == http.MethodPost {
		result, status := s.startHubHandover(s.actorForRequest(r))
		writeJSON(w, status, result)
		return
	}
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
}

func (s *Server) adminClientsRevokeAll(w http.ResponseWriter, r *http.Request) {
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "access state unavailable"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	s.mu.Lock()
	revoked := 0
	for id, record := range s.managedMCP {
		if record.TokenKind == "legacy_ctl" {
			continue
		}
		if record.RevokedAt == 0 {
			record.RevokedAt = time.Now().Unix()
			s.managedMCP[id] = record
			revoked++
		}
	}
	err := s.saveManagedMCPStateLocked()
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked_count": revoked})
}

func (s *Server) adminClientDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "access state unavailable"})
		return
	}
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	id, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/admin/api/clients/"))
	if err != nil || id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid token id"})
		return
	}
	if oauthOnboardedRequest(r) {
		s.writeDelegatedConnectionChange(w, r, id, "", true)
		return
	}
	s.mu.Lock()
	record, ok := s.managedMCP[id]
	if ok && record.RevokedAt == 0 {
		record.RevokedAt = time.Now().Unix()
		s.managedMCP[id] = record
		err = s.saveManagedMCPStateLocked()
	}
	if client, registered := s.oauthClients[id]; !ok && registered {
		ok = true
		client.Revoked = true
		s.oauthClients[id] = client
		err = s.saveOAuthClientsStateLocked()
	}
	s.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "MCP token not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": true, "token_id": id})
}

func (s *Server) adminMCPResourcesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	if err := s.normalizePublicTargetArgs(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	target := firstString(req, "target", "server_id", "agent_id")
	if target == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing target"})
		return
	}
	if err := authorizeToolCall(r, target, "resources/list"); err != nil {
		s.auditToolDecision(r, target, "resources/list", nil, "deny", err.Error(), nil, http.StatusForbidden)
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	args := map[string]any{}
	result, status := s.executeMCPTool(r, target, "resources/list", args, truthy(req["background"]), timeoutFromReq(req, s.cfg.DefaultTimeout), "")
	writeJSON(w, status, result)
}

func (s *Server) adminMCPResourceRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	if err := s.normalizePublicTargetArgs(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	target := firstString(req, "target", "server_id", "agent_id")
	uri := firstString(req, "uri")
	if target == "" || uri == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing target or uri"})
		return
	}
	if err := authorizeToolCall(r, target, "resources/read"); err != nil {
		s.auditToolDecision(r, target, "resources/read", map[string]any{"uri": uri}, "deny", err.Error(), nil, http.StatusForbidden)
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	result, status := s.executeMCPTool(r, target, "resources/read", map[string]any{"uri": uri}, truthy(req["background"]), timeoutFromReq(req, s.cfg.DefaultTimeout), "")
	writeJSON(w, status, result)
}

func (s *Server) adminOverview(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	servers := s.publicServersLockedWithDetail(r, true)
	jobs := s.adminJobsDataLocked()
	audit := append([]auditEvent(nil), s.audit...)
	clients := s.managedMCPClientsLocked()
	s.mu.Unlock()
	hubPublicURL := firstNonEmpty(os.Getenv("HUB_PUBLIC_URL"), s.cfg.PublicOrigin, s.origin(r))
	tunnel := map[string]any{
		"mode":       os.Getenv("TUNNEL_MODE"),
		"public_url": hubPublicURL,
		"frp": map[string]any{
			"enabled":       truthyString(os.Getenv("FRP_ENABLE")),
			"domain":        os.Getenv("FRP_DOMAIN"),
			"subdomain":     os.Getenv("FRP_SUBDOMAIN"),
			"server_addr":   os.Getenv("FRP_SERVER_ADDR"),
			"server_port":   os.Getenv("FRP_SERVER_PORT"),
			"token_present": os.Getenv("FRP_TOKEN") != "",
		},
	}
	// Aggregate shell builds from heartbeat data.
	shellBuilds := map[string]any{
		"latest":   0,
		"oldest":   0,
		"versions": map[string]int{},
	}
	{
		buildCounts := map[string]int{}
		for _, srv := range servers {
			if meta, ok := srv["meta"].(map[string]any); ok {
				if bv, ok := meta["build_version"]; ok && bv != nil {
					ver := fmt.Sprintf("%v", bv)
					if f, ok := bv.(float64); ok {
						ver = fmt.Sprintf("%d", int(f))
					}
					if ver != "" && ver != "0" {
						buildCounts[ver]++
					}
				}
			}
		}
		versions := map[string]int{}
		latest := 0
		oldest := 0
		for ver, count := range buildCounts {
			versions[ver] = count
			v, _ := strconv.Atoi(ver)
			if v > latest {
				latest = v
			}
			if oldest == 0 || (v > 0 && v < oldest) {
				oldest = v
			}
		}
		shellBuilds["latest"] = latest
		shellBuilds["oldest"] = oldest
		shellBuilds["versions"] = versions
	}
	// Read update state.
	updateState := map[string]any{
		"current":     map[string]string{"status": "idle"},
		"last_result": nil,
	}
	if st, err := ReadUpdateState(s.updateStatePath); err == nil {
		st = EnsureDefaultUpdateState(st)
		updateState["current"] = map[string]string{"status": st.Current.Status}
		if st.LastResult != nil {
			updateState["last_result"] = st.LastResult
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "build": map[string]any{"name": "gptadmin-go-hub", "build_version": BuildVersion, "git_commit": GitCommit}, "now": time.Now().Unix(), "now_fmt": time.Now().Format("2006-01-02 15:04:05 MST"), "hub_public_url": hubPublicURL, "public_origin": s.cfg.PublicOrigin, "mcp_resource": s.resource(r), "tunnel": tunnel, "servers": servers, "server_counts": serverStatusCounts(servers), "shell_builds": shellBuilds, "update": updateState, "clients": clients, "client_count": len(clients), "clients_with_multiple_ips": []any{}, "jobs": jobs, "audit": audit, "state_files": map[string]any{"mode": "go-persistent", "registry_state": s.registryStatePath(), "mcp_token_state": s.managedMCPStatePath(), "failover_config": s.failoverConfigPath(), "failover_state": s.failoverStatePath()}, "failover_config": s.failover, "settings": s.settings})
}

func (s *Server) adminTriggerUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}

	// Serialize the decision through supervisor handoff. The worker takes
	// this same lock before reading the accepted request and publishing its result.
	lock, err := AcquireUpdateLock(s.updateLockPath)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "update already running"})
		return
	}
	defer ReleaseUpdateLock(lock)
	st, err := ReadUpdateState(s.updateStatePath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "failed to read update state"})
		return
	}
	st = EnsureDefaultUpdateState(st)
	if st.Current.Status == "running" || (s.updateLauncher != nil && s.updateLauncher.CheckUpdateRunning()) {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "update already running"})
		return
	}

	// Mark running in state file.
	st.Current.Status = "running"
	now := time.Now().Unix()
	if st.LastResult != nil {
		st.LastResult.StartedAt = now
	} else {
		st.LastResult = &UpdateResult{StartedAt: now}
	}
	if err := WriteUpdateState(s.updateStatePath, st); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "failed to write state"})
		return
	}

	// Launch via external supervisor.
	if s.updateLauncher == nil {
		st.Current.Status = "idle"
		st.LastResult = &UpdateResult{
			Status:     "error",
			Message:    "update launcher not initialized",
			StartedAt:  now,
			FinishedAt: time.Now().Unix(),
		}
		WriteUpdateState(s.updateStatePath, st)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "update launcher not configured"})
		return
	}
	if err := s.updateLauncher.LaunchUpdate(); err != nil {
		// Reset state on launch failure.
		st.Current.Status = "idle"
		st.LastResult = &UpdateResult{
			Status:     "error",
			Message:    err.Error(),
			StartedAt:  now,
			FinishedAt: time.Now().Unix(),
		}
		WriteUpdateState(s.updateStatePath, st)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "failed to start update"})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "status": "running"})
}

func (s *Server) adminMCPIssueToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if oauthOnboardedRequest(r) {
		s.adminOAuthDelegateIssue(w, r)
		return
	}
	var req struct {
		Role       string `json:"role"`
		ProfileID  string `json:"profile_id"`
		ClientID   string `json:"client_id"`
		TTLDays    int    `json:"ttl_days"`
		AccessMode string `json:"access_mode"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		clientID = "custom-mcp-client"
	}
	ttlDays := req.TTLDays
	if ttlDays == 0 {
		ttlDays = defaultManagedMCPTokenTTLDays
	}
	if ttlDays < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "ttl_days must be zero or positive"})
		return
	}
	role, roleErr := normalizedAccessRole(req.Role)
	if roleErr != nil {
		writeJSON(w, 400, map[string]any{"detail": roleErr.Error()})
		return
	}
	origin := s.origin(r)
	resource := s.resource(r)
	accessMode := strings.ToLower(strings.TrimSpace(req.AccessMode))
	if accessMode == "" {
		accessMode = accessModeFull
	}
	if accessMode != accessModeFull && accessMode != accessModeReadonly {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "access_mode must be full or readonly"})
		return
	}
	if req.ProfileID != "" {
		profiles, err := s.accessProfilesSnapshot()
		if err != nil {
			writeAccessProfileError(w, err)
			return
		}
		profile, ok := profiles[req.ProfileID]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "access profile not found"})
			return
		}
		if profile.InspectAllFiles && !s.ownerMayGrantFullInspection(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "owner authentication is required to issue an inspect_all_files connection"})
			return
		}
	}
	token, record, err := s.issueManagedMCPTokenWithMode(clientID, ttlDays, origin, resource, accessMode, req.ProfileID, role)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": err.Error()})
		return
	}
	writeManagedMCPTokenIssued(w, token, record, ttlDays)
}

func writeManagedMCPTokenIssued(w http.ResponseWriter, token string, record managedMCPToken, ttlDays int) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"client_id":    record.ClientID,
		"access_mode":  record.AccessMode,
		"token_id":     record.ID,
		"role":         record.Role,
		"access_token": token,
		"token_type":   "Bearer",
		"expires_in":   ttlDays * 24 * 3600,
		"issuer":       record.Issuer,
		"audience":     record.Audience,
		"mcp_url":      record.Issuer + "/mcp",
	})
}

func (s *Server) issueManagedMCPToken(clientID string, ttlDays int, origin, resource string) (string, managedMCPToken, error) {
	return s.issueManagedMCPTokenWithMode(clientID, ttlDays, origin, resource, accessModeFull, "")
}

func newManagedMCPToken(clientID string, ttlDays int, origin, resource, accessMode, profileID, role string, now int64) (string, managedMCPToken, error) {
	scope := "gptadmin.read gptadmin.exec"
	if accessMode == accessModeReadonly {
		scope = "gptadmin.read gptadmin.inspect"
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", managedMCPToken{}, err
	}
	record := managedMCPToken{ID: newID(), ClientID: clientID, Role: role, TokenKind: "durable", Issuer: origin, Audience: resource, Scope: scope, AccessMode: accessMode, ProfileID: profileID, IssuedAt: now}
	if ttlDays > 0 {
		record.ExpiresAt = now + int64(ttlDays)*86400
	}
	token := "gptk_" + record.ID + "_" + base64.RawURLEncoding.EncodeToString(secret)
	digest := sha256.Sum256([]byte(token))
	record.TokenDigest = hex.EncodeToString(digest[:])
	record.TokenValue = token
	return token, record, nil
}
func (s *Server) issueManagedMCPTokenWithMode(clientID string, ttlDays int, origin, resource, accessMode, profileID string, roles ...string) (string, managedMCPToken, error) {
	role := "client"
	if len(roles) > 0 {
		var err error
		role, err = normalizedAccessRole(roles[0])
		if err != nil {
			return "", managedMCPToken{}, err
		}
	}
	token, record, err := newManagedMCPToken(clientID, ttlDays, origin, resource, accessMode, profileID, role, s.now().Unix())
	if err != nil {
		return "", managedMCPToken{}, err
	}
	s.mu.Lock()
	s.managedMCP[record.ID] = record
	err = s.saveManagedMCPStateLocked()
	s.mu.Unlock()
	if err != nil {
		return "", managedMCPToken{}, err
	}
	return token, record, nil
}
func (s *Server) adminMCPTokenAction(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/mcp/tokens/"), "/"), "/")
	if len(parts) != 2 || parts[0] == "" {
		writeJSON(w, 404, map[string]any{"detail": "not found"})
		return
	}
	id, err := url.PathUnescape(parts[0])
	if err != nil {
		writeJSON(w, 400, map[string]any{"detail": "invalid token id"})
		return
	}
	if parts[1] == "value" && r.Method == http.MethodGet {
		s.adminTokenValue(w, r, id)
		return
	}
	if parts[1] != "rotate" || r.Method != http.MethodPost {
		writeJSON(w, 404, map[string]any{"detail": "not found"})
		return
	}
	if err = s.refreshAccessState(); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "access state unavailable"})
		return
	}
	s.mu.Lock()
	record, ok := s.managedMCP[id]
	if !ok {
		s.mu.Unlock()
		writeJSON(w, 404, map[string]any{"detail": "token not found"})
		return
	}
	if record.RevokedAt != 0 {
		s.mu.Unlock()
		writeJSON(w, 409, map[string]any{"detail": "token already revoked"})
		return
	}
	if record.TokenKind == browserGrepMeshTokenKind {
		s.mu.Unlock()
		writeJSON(w, 409, map[string]any{"detail": "revoke and enroll again from the GrepMesh Browser panel"})
		return
	}
	if record.TokenKind != "durable" && record.TokenKind != "managed_jwt" && record.TokenKind != "" {
		s.mu.Unlock()
		writeJSON(w, 400, map[string]any{"detail": "token kind cannot be rotated here"})
		return
	}
	token, replacement, err := newManagedMCPToken(record.ClientID, 0, s.origin(r), s.resource(r), record.AccessMode, record.ProfileID, record.Role, s.now().Unix())
	if err == nil {
		replacement.ExpiresAt = record.ExpiresAt
		replacement.ProfileVersion = record.ProfileVersion
		replacement.OwnerDelegate, replacement.OwnerConsent = record.OwnerDelegate, record.OwnerConsent
		replacement.SecretSet, replacement.InstructionOverride = record.SecretSet, record.InstructionOverride
		replacement.DisabledTools = record.DisabledTools
		record.RevokedAt = s.now().Unix()
		s.managedMCP[id] = record
		s.managedMCP[replacement.ID] = replacement
		err = s.saveManagedMCPStateLocked()
	}
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, 409, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "replaced_token_id": id, "token_id": replacement.ID, "client_id": replacement.ClientID, "role": replacement.Role, "access_mode": replacement.AccessMode, "access_token": token, "token_type": "Bearer", "mcp_url": s.origin(r) + "/mcp"})
}

func (s *Server) adminJobs(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("view") == "compact" {
		s.adminCompactJobs(w, r)
		return
	}
	limit, offset := 200, 0
	for key, dest := range map[string]*int{"limit": &limit, "offset": &offset} {
		if raw := r.URL.Query().Get(key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || (key == "limit" && (n < 1 || n > 500)) {
				writeJSON(w, 400, map[string]any{"detail": "invalid jobs pagination"})
				return
			}
			*dest = n
		}
	}
	s.mu.Lock()
	serverID := strings.TrimSpace(r.URL.Query().Get("server_id"))
	var jobs map[string]any
	if serverID == "" {
		jobs = s.adminJobsDataLocked(offset, limit)
	} else if strings.HasPrefix(serverID, "shell:") && strings.TrimSpace(strings.TrimPrefix(serverID, "shell:")) != "" {
		jobs = s.adminJobsForServerLocked(serverID, offset, limit)
	} else {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "server_id must be an exact shell:<name> target"})
		return
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	query := r.URL.Query()
	limit := 100
	offset := 0
	var err error
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 500 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "limit must be between 1 and 500"})
			return
		}
	}
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		offset, err = strconv.Atoi(raw)
		if err != nil || offset < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "offset must be non-negative"})
			return
		}
	}
	var all []auditEvent
	if r.URL.Query().Get("recent") == "1" {
		all, err = s.auditSnapshot(5000)
	} else {
		all, err = s.auditSnapshot()
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "recent audit history unavailable"})
		return
	}
	nameFilter := strings.TrimSpace(query.Get("name"))
	actorFilter := strings.TrimSpace(query.Get("actor"))
	targetFilter := strings.TrimSpace(query.Get("target"))
	textFilter := strings.ToLower(strings.TrimSpace(query.Get("q")))
	// Timeline clients are discovered from actual audited requests; hiding a noisy
	// client must not exhaust the page before quieter clients can be shown.
	since := int64(0)
	if raw := strings.TrimSpace(query.Get("since")); raw != "" {
		since, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || since < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "since must be a unix timestamp"})
			return
		}
	}
	recent := query.Get("recent") == "1"
	excluded := make(map[string]bool)
	for _, client := range query["exclude_client"] {
		if client != "" {
			excluded[client] = true
		}
	}
	clientCounts := make(map[string]int)
	filtered := make([]auditEvent, 0, len(all))
	for _, event := range all {
		if nameFilter != "" && event.Name != nameFilter {
			continue
		}
		if since > 0 {
			when, parseErr := time.Parse(time.RFC3339Nano, event.Time)
			if parseErr != nil || when.Unix() < since {
				continue
			}
		}
		client := auditClient(event.Fields)
		clientCounts[client]++
		if excluded[client] {
			continue
		}
		if actorFilter != "" && firstString(event.Fields, "actor", "client_id", "subject") != actorFilter {
			continue
		}
		if targetFilter != "" && firstString(event.Fields, "target", "server_id", "agent_id") != targetFilter {
			continue
		}
		if textFilter != "" {
			encoded, _ := json.Marshal(event)
			if !strings.Contains(strings.ToLower(string(encoded)), textFilter) {
				continue
			}
		}
		filtered = append(filtered, event)
	}
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	items := filtered[offset:end]
	if recent {
		items = make([]auditEvent, 0, end-offset)
		for i := offset; i < end; i++ {
			items = append(items, filtered[total-1-i])
		}
	}
	response := map[string]any{"events": items, "count": len(items), "total": total, "offset": offset, "audit_log": "durable-jsonl", "clients": clientCounts,
		"as_of": time.Now().UTC().Format(time.RFC3339Nano), "status": "partial", "total_exact": false,
		"coverage": map[string]any{"complete": false, "reason_code": "bounded_audit_window"},
	}
	if end < total {
		response["next_offset"] = end
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) adminApprovals(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	s.mu.Lock()
	items := s.approvalSnapshotLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"approvals": items})
}

func (s *Server) adminApproval(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/approvals/"), "/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid approval id"})
		return
	}
	s.mu.Lock()
	approval, ok := s.approvals[id]
	if ok && (approval.Status == "pending" || approval.inboxAction != "" && approval.Status == "approved") && !s.now().Before(approval.ExpiresAt) {
		approval.Status = "expired"
	}
	if !ok {
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "approval not found"})
		return
	}
	if r.Method == http.MethodGet {
		result := *approval
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, result)
		return
	}
	if r.Method != http.MethodPost {
		s.mu.Unlock()
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if approval.inboxAction != "" {
		s.mu.Unlock()
		http.Error(w, "request-specific passkey required", http.StatusForbidden)
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := readJSON(r, &req); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	if approval.Status != "pending" {
		status := approval.Status
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "approval is no longer pending", "status": status})
		return
	}
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "approve":
		approval.Status = "approved"
	case "reject":
		approval.Status = "rejected"
	default:
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "action must be approve or reject"})
		return
	}
	result := *approval
	s.mu.Unlock()
	s.addApprovalAudit(result)
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) approvalSnapshotLocked() []approvalRequest {
	items := make([]approvalRequest, 0, len(s.approvals))
	now := s.now()
	for _, approval := range s.approvals {
		if (approval.Status == "pending" || approval.inboxAction != "" && approval.Status == "approved") && !now.Before(approval.ExpiresAt) {
			approval.Status = "expired"
		}
		items = append(items, *approval)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	return items
}

func (s *Server) addApprovalAudit(approval approvalRequest) {
	s.mu.Lock()
	s.addAuditLocked("approval_"+approval.Status, map[string]any{
		"approval_id": approval.ID, "profile_id": approval.ProfileID, "actor": approval.Actor,
		"target": approval.Target, "tool": approval.Tool, "arguments_digest": approval.ArgumentsDigest,
	})
	s.mu.Unlock()
}

func (s *Server) adminRotateOAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !s.requireSensitiveSecurityReauth(w, r) {
		return
	}
	if strings.TrimSpace(s.cfg.EnvFile) == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "OAuth env file is not configured"})
		return
	}
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "failed to generate OAuth secret"})
		return
	}
	secret := hex.EncodeToString(secretBytes)
	if err := replaceEnvValue(s.cfg.EnvFile, "OAUTH_CLIENT_SECRET", secret); errors.Is(err, errEnvWriterBusy) {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": err.Error()})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "failed to persist OAuth secret"})
		return
	}
	s.cfg.OAuthClientSecret = secret
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"restart_required": true,
		"message":          "OAuth secret rotated. Restart the Hub to load the persisted value for all workers.",
	})
}

func (s *Server) adminSecurityEnv(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	data, err := os.ReadFile(s.cfg.EnvFile)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "env file not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "failed to read env metadata"})
		return
	}
	variables := make([]map[string]any, 0)
	heartbeat := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "SHELLMCP_HEARTBEAT" {
			heartbeat = truthyString(value)
		}
		variables = append(variables, map[string]any{
			"key":       key,
			"present":   value != "",
			"length":    len(value),
			"sensitive": sensitiveEnvKey(key),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"variables": variables, "shellmcp_heartbeat": heartbeat})
}

func (s *Server) adminSecurityHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if !s.requireSensitiveSecurityReauth(w, r) {
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil || req.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "enabled boolean is required"})
		return
	}
	if strings.TrimSpace(s.cfg.EnvFile) == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "env file is not configured"})
		return
	}
	value := "0"
	if *req.Enabled {
		value = "1"
	}
	if err := replaceEnvValue(s.cfg.EnvFile, "SHELLMCP_HEARTBEAT", value); errors.Is(err, errEnvWriterBusy) {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": err.Error()})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "failed to persist heartbeat setting"})
		return
	}
	s.addSecurityAudit("security_heartbeat_changed", map[string]any{"enabled": *req.Enabled, "restart_required": true})
	writeJSON(w, http.StatusOK, map[string]any{"enabled": *req.Enabled, "restart_required": true, "message": "Restart the ShellMCP service to apply the setting."})
}

func sensitiveEnvKey(key string) bool {
	key = strings.ToUpper(key)
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "BEARER", "API_KEY", "PRIVATE_KEY"} {
		if strings.Contains(key, marker) {
			return true
		}
	}
	return false
}

var errEnvWriterBusy = errors.New("installation settings busy; retry after the current operation")

func replaceEnvValue(filename, key, value string) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0o750); err != nil {
		return err
	}
	return withEnvWriter(filename, func() error { return replaceEnvValueLocked(filename, key, value) })
}

func replaceEnvValueLocked(filename, key, value string) error {
	data, err := os.ReadFile(filename)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	prefix := key + "="
	replaced := false
	for i, line := range lines {
		if strings.HasPrefix(line, prefix) {
			lines[i] = prefix + value
			replaced = true
		}
	}
	if !replaced {
		lines = append(lines, prefix+value)
	}
	tmp := filename + ".tmp-" + newID()
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filename); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *Server) adminClients(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("view") == "connections" {
		s.adminLogicalConnections(w, r)
		return
	}
	if r.URL.Query().Get("view") == "credentials" {
		s.adminConnectionCredentials(w, r)
		return
	}
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, 503, map[string]any{"detail": "access state unavailable"})
		return
	}
	control := s.ownerMayGrantFullInspection(r)
	s.mu.Lock()
	clients := s.managedMCPClientsLocked()
	if oauthOnboardedRequest(r) {
		actor, delegation := s.oauthDelegateLocked(r)
		if delegation == nil {
			s.mu.Unlock()
			writeJSON(w, 403, map[string]any{"detail": "connection management is not delegated"})
			return
		}
		clients = slices.DeleteFunc(clients, func(record managedMCPToken) bool { return !s.delegatedTargetAllowedLocked(actor, record.ID) })
	}
	bundle := authSnapshot{Tokens: &managedMCPTokenState{Tokens: s.managedMCP}, Clients: &oauthClientsState{Clients: s.oauthClients}, Profiles: &accessProfilesState{Profiles: s.accessProfiles}}
	now := s.now().Unix()
	owner := clientAccessOwnerActor(s.bindingOwnerLocked(r, control), bundle, requestAccessMode(r) == accessModeReadonly, now) != ""
	writer := s.authContinuityEnabled() && s.authInitialized && !s.authState.Pending && s.authWriteErrorLocked() == nil
	inventory := operationRegistry[4].clientList(clients, bundle, owner, writer, control, now)
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"clients": inventory, "client_count": len(inventory)})
}

func (s *Server) managedMCPClientsLocked() []managedMCPToken {
	clients := make([]managedMCPToken, 0, len(s.managedMCP)+len(s.oauthClients)+1)
	for _, record := range s.managedMCP {
		clients = append(clients, record)
	}
	for clientID, metadata := range s.oauthClients {
		clients = append(clients, oauthClientInventory(metadata, clientID))
	}
	if s.cfg.CtlToken != "" && s.legacyCtlTokenAllowed() {
		clients = append(clients, managedMCPToken{
			ID:         "legacy-ctl",
			ClientID:   "legacy-ctl",
			TokenKind:  "legacy_ctl",
			Scope:      "legacy transition credential",
			AccessMode: accessModeFull,
		})
	}
	return clients
}

func serverStatusCounts(servers []map[string]any) map[string]int {
	counts := map[string]int{"online": 0, "offline": 0, "stale": 0, "awaiting_approval": 0}
	for _, srv := range servers {
		if st, _ := srv["status"].(string); st != "" {
			counts[st]++
		}
	}
	return counts
}

const adminSessionCookieName = "gptadmin_admin_session"
const adminSessionTTL = 12 * time.Hour

func (s *Server) adminIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin" && r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	if !s.adminSessionValid(r) {
		s.renderAdminLogin(w, r, "")
		return
	}
	http.Redirect(w, r, "/admin/index.html", http.StatusFound)
}

func (s *Server) adminStatic(w http.ResponseWriter, r *http.Request) {
	if !s.adminSessionValid(r) {
		if wantsHTML(r) || r.URL.Path == "/admin/" || r.URL.Path == "/admin/index.html" {
			s.renderAdminLogin(w, r, "")
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	root := filepath.Join(s.cfg.PublicDir, "admin")
	fs := http.StripPrefix("/admin/", http.FileServer(http.Dir(root)))
	fs.ServeHTTP(w, r)
}

// adminLegacyStatic preserves old bookmarks and the existing session gate.
// Operational panels now live in the primary React application.
func (s *Server) adminLegacyStatic(w http.ResponseWriter, r *http.Request) {
	if !s.adminSessionValid(r) {
		if wantsHTML(r) || strings.HasPrefix(r.URL.Path, "/admin/legacy/") {
			s.renderAdminLogin(w, r, "")
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/admin/#overview", http.StatusFound)
}

func (s *Server) adminLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if s.adminSessionValid(r) {
			http.Redirect(w, r, safeAdminNext(r.FormValue("next")), http.StatusFound)
			return
		}
		s.renderAdminLogin(w, r, "")
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			s.renderAdminLogin(w, r, "bad request")
			return
		}
		if !s.adminCredentialOK(r, r.FormValue("password"), r.FormValue("mfa_code")) {
			reason := "bad_password"
			message := "неверный пароль"
			if hmac.Equal([]byte(r.FormValue("password")), []byte(s.cfg.AdminPassword)) {
				reason, message = "mfa_required_or_invalid", "нужен корректный MFA-код"
			}
			s.authAudit("admin_login_denied", r, map[string]any{"reason": reason})
			if s.authFailureRateLimited(w, r) {
				return
			}
			s.renderAdminLogin(w, r, message)
			return
		}
		s.startAdminSession(w, r)
		s.authAudit("admin_login_ok", r, map[string]any{"auth_kind": "admin_password"})
		http.Redirect(w, r, safeAdminNext(r.FormValue("next")), http.StatusFound)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) adminLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: adminSessionCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: isSecureRequest(r) || strings.HasPrefix(s.origin(r), "https://"), SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

func (s *Server) renderAdminLogin(w http.ResponseWriter, r *http.Request, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'")
	next := safeAdminNext(r.URL.Query().Get("next"))
	if r.Method == http.MethodPost && strings.HasPrefix(r.PostForm.Get("next"), "/oauth/authorize?") {
		next = safeAdminNext(r.PostForm.Get("next"))
	}
	if next == "/admin/login" || next == "/admin/logout" {
		next = "/admin/"
	}
	errHTML := ""
	if errMsg != "" {
		errHTML = `<div class="err">` + html.EscapeString(errMsg) + `</div>`
	}
	mfaHTML := ""
	if s.securityRequiresMFA() {
		passkeyEnrolled := s.webAuthnEnrolled()
		mfaRequired := " required"
		if passkeyEnrolled {
			mfaRequired = ""
		}
		mfaHTML = `<label for="mfa_code">MFA-код</label><input id="mfa_code" name="mfa_code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}"` + mfaRequired + `>`
		if passkeyEnrolled {
			mfaHTML += `<button id="webauthn-login" type="button">Войти с passkey</button><div id="webauthn-status" class="foot" role="status" aria-live="polite"></div><script>
(function () {
  const form = document.getElementById('login-form');
  const button = document.getElementById('webauthn-login');
  const status = document.getElementById('webauthn-status');
  const decode = (value) => Uint8Array.from(atob(value.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - value.length % 4) % 4)), (char) => char.charCodeAt(0));
  const encode = (value) => { let binary = ''; new Uint8Array(value).forEach((byte) => { binary += String.fromCharCode(byte); }); return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, ''); };
  const fail = (error) => { status.textContent = error instanceof Error ? error.message : 'Passkey не подтверждён'; button.disabled = false; };
  button.addEventListener('click', async () => {
    button.disabled = true;
    status.textContent = 'Подтвердите passkey в браузере';
    try {
      if (!window.PublicKeyCredential || !navigator.credentials) throw new Error('Этот браузер не поддерживает passkey');
      const begin = await fetch('/admin/api/security/mfa/webauthn/login/begin', { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json' }, body: '{}' });
      if (!begin.ok) throw new Error('Не удалось начать проверку passkey');
      const options = (await begin.json()).publicKey;
      options.challenge = decode(options.challenge);
      if (options.allowCredentials) options.allowCredentials = options.allowCredentials.map((item) => ({ ...item, id: decode(item.id) }));
      const credential = await navigator.credentials.get({ publicKey: options });
      if (!credential) throw new Error('Passkey не выбран');
      const response = credential.response;
      const finish = await fetch('/admin/api/security/mfa/webauthn/login/finish', { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: credential.id, rawId: encode(credential.rawId), response: { clientDataJSON: encode(response.clientDataJSON), authenticatorData: encode(response.authenticatorData), signature: encode(response.signature), userHandle: response.userHandle ? encode(response.userHandle) : null }, type: credential.type }) });
      if (!finish.ok) throw new Error('Сервер отклонил passkey');
      document.getElementById('mfa_code').required = false;
      form.submit();
    } catch (error) { fail(error); }
  });
}());
</script>`
		}
	}
	page := `<!doctype html><html lang="ru"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>BezHands Login</title><style>
:root{color-scheme:dark}*{box-sizing:border-box}body{margin:0;min-height:100vh;display:grid;place-items:center;background:radial-gradient(circle at 20% 0,#1d2b64 0,#090d18 36%,#05070c 100%);color:#e5eefc;font-family:Inter,system-ui,-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif}.card{width:min(460px,calc(100vw - 32px));padding:30px;border:1px solid rgba(148,163,184,.24);border-radius:26px;background:rgba(15,23,42,.86);box-shadow:0 24px 80px rgba(0,0,0,.42);backdrop-filter:blur(16px)}h1{margin:0 0 8px;font-size:28px}.muted{margin:0 0 22px;color:#94a3b8;line-height:1.45}.hint{margin:0 0 18px;padding:12px 14px;border-radius:16px;background:rgba(56,189,248,.08);border:1px solid rgba(56,189,248,.18);color:#cbd5e1;line-height:1.45}.hint code{color:#fff}.err{margin:0 0 14px;padding:10px 12px;border-radius:14px;background:rgba(239,68,68,.14);border:1px solid rgba(239,68,68,.35);color:#fecaca}label{display:block;margin-bottom:8px;color:#cbd5e1;font-size:14px}input,button{width:100%;padding:14px 15px;border-radius:16px;font-size:16px}input{border:1px solid #334155;background:#0b1220;color:#fff;outline:none}input:focus{border-color:#38bdf8;box-shadow:0 0 0 3px rgba(56,189,248,.16)}button{margin-top:14px;border:0;background:linear-gradient(135deg,#7c3aed,#06b6d4);color:white;font-weight:800;cursor:pointer}.foot{margin-top:16px;color:#64748b;font-size:12px;text-align:center}</style></head><body><main class="card"><h1>BezHands</h1><p class="muted">Введите пароль администратора вашей установки. Если BezHands устанавливали не вы, запросите пароль у администратора. При стандартной установке Linux/macOS пароль хранится в защищённом файле настроек, а Windows-установщик показывает его в конце установки. Пароля по умолчанию нет.</p><div class="hint"><a href="https://became.bezrabotnyi.com/#/docs/CONFIGURATION" target="_blank" rel="noopener">Где найти пароль и как задать его в настройках</a></div>` + errHTML + `<form id="login-form" method="post" action="/admin/login"><input type="hidden" name="next" value="` + html.EscapeString(next) + `"><label for="password">Пароль администратора</label><input id="password" name="password" type="password" autocomplete="current-password" autofocus required>` + mfaHTML + `<button type="submit">Войти</button></form><div class="foot">session cookie · 12h</div></main></body></html>`
	_, _ = io.WriteString(w, page)
}

func (s *Server) adminSessionValid(r *http.Request) bool {
	if r.Header.Get("X-GPTAdmin-Airlock-Identity") != "" {
		_, ok := s.airlockUIIdentity(r)
		return ok
	}
	if s.cfg.AdminPassword == "" {
		return true
	}
	for _, cookie := range r.Cookies() {
		if cookie.Name != adminSessionCookieName || cookie.Value == "" {
			continue
		}
		parts := strings.Split(cookie.Value, ".")
		if len(parts) != 2 {
			continue
		}
		exp, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || exp < time.Now().Unix() {
			continue
		}
		mac, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			continue
		}
		want := s.adminSessionMAC(parts[0])
		if hmac.Equal(mac, want) {
			return true
		}
	}
	return false
}

func (s *Server) authenticatedAdminCookie(r *http.Request) bool {
	if s.cfg.AdminPassword == "" {
		return false
	}
	for _, cookie := range r.Cookies() {
		if cookie.Name != adminSessionCookieName || cookie.Value == "" {
			continue
		}
		parts := strings.Split(cookie.Value, ".")
		if len(parts) != 2 {
			continue
		}
		exp, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || exp < time.Now().Unix() {
			continue
		}
		mac, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err == nil && hmac.Equal(mac, s.adminSessionMAC(parts[0])) {
			return true
		}
	}
	return false
}

func (s *Server) signAdminSession(expires time.Time) string {
	payload := strconv.FormatInt(expires.Unix(), 10)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.adminSessionMAC(payload))
}

func (s *Server) adminSessionMAC(payload string) []byte {
	secret := firstNonEmpty(s.cfg.OAuthClientSecret, s.cfg.AdminPassword, s.cfg.CtlToken, "gptadmin-admin-session")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("admin-session:" + payload))
	return mac.Sum(nil)
}

func wantsHTML(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	return strings.Contains(accept, "text/html")
}

func isSecureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.EqualFold(r.Header.Get("X-Forwarded-Ssl"), "on")
}

func safeAdminNext(v string) string {
	if v == "" {
		return "/admin/"
	}
	if strings.HasPrefix(v, "/oauth/authorize?") {
		// Only return to the local consent form after the normal owner login.
		if next, err := url.ParseRequestURI(v); err == nil && next.Host == "" && next.Path == "/oauth/authorize" {
			return v
		}
	}
	cloudOS := strings.HasPrefix(v, "/cloudos") && !strings.HasPrefix(v, "//")
	if (!strings.HasPrefix(v, "/admin/") && !cloudOS) || strings.HasPrefix(v, "/admin/api/") {
		return "/admin/"
	}
	return v
}

func (s *Server) addAuditLocked(name string, fields map[string]any) {
	fields = mapValue(s.maskOutput(nil, fields, false))
	event := auditEvent{Time: time.Now().Format(time.RFC3339), Name: name, Fields: fields}
	s.appendAuditMemoryLocked(event)
	s.enqueueTelemetryAudit(event)
	if path := s.auditStatePath(); path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			log.Printf("audit state directory failed path=%s err=%v", path, err)
			return
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			log.Printf("audit state append failed path=%s err=%v", path, err)
			return
		}
		_ = file.Chmod(0o600)
		if err := json.NewEncoder(file).Encode(event); err != nil {
			log.Printf("audit state encode failed path=%s err=%v", path, err)
		}
		if err := file.Close(); err != nil {
			log.Printf("audit state close failed path=%s err=%v", path, err)
		}
	}
}

func (s *Server) auditStatePath() string {
	if s.cfg.AuditStateFile != "" {
		return s.cfg.AuditStateFile
	}
	if s.cfg.ConfigDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.ConfigDir, "audit.jsonl")
}

func readJSON(r *http.Request, dst any) error {
	body, err := io.ReadAll(http.MaxBytesReader(nilWriter{}, r.Body, 64<<20))
	if err != nil {
		return err
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return errors.New("empty JSON body")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return err
	}
	if p, ok := dst.(*map[string]any); ok && containsDraftKey(*p) {
		if err := rejectDuplicateJSONKeys(body); err != nil {
			return errors.New("invalid draft JSON")
		}
	}
	return nil
}

type nilWriter struct{}

func (nilWriter) Header() http.Header         { return http.Header{} }
func (nilWriter) Write(b []byte) (int, error) { return len(b), nil }
func (nilWriter) WriteHeader(statusCode int)  {}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"json encode failed"}`)
	}
	b = append(b, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func mcpToolResult(payload any) map[string]any {
	if m, ok := payload.(map[string]any); ok && firstString(m, "status") == "failed" && m["next_action"] == nil && firstString(mapValue(m["error"]), "code") != "execute_facade_retired" {
		payload = failedNextStep(m)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{"error":"json encode failed"}`)
	}
	out := map[string]any{
		"resultType":        "complete",
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": payload,
	}
	if m, ok := payload.(map[string]any); ok && m["executed"] == false && m["error"] != nil {
		out["isError"] = true
	}
	return out
}

const (
	mcpTaskTTLMS          = 24 * 60 * 60 * 1000
	mcpTaskPollIntervalMS = 1000
)

func mcpTasksOptedIn(params map[string]any) bool {
	meta := mapValue(params["_meta"])
	caps := mapValue(meta["io.modelcontextprotocol/clientCapabilities"])
	extensions := mapValue(caps["extensions"])
	capability, _ := extensions["io.modelcontextprotocol/tasks"].(map[string]any)
	return capability != nil
}

func mcpTasksCapabilityError(modern bool) map[string]any {
	if !modern {
		return map[string]any{"code": -32003, "message": "client did not advertise io.modelcontextprotocol/tasks"}
	}
	return map[string]any{
		"code": -32021, "message": "Missing required client capability",
		"data": map[string]any{"requiredCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}},
	}
}

func mcpTaskTime(ts float64) string {
	if ts <= 0 {
		return ""
	}
	sec := int64(ts)
	nsec := int64((ts - float64(sec)) * 1e9)
	return time.Unix(sec, nsec).UTC().Format(time.RFC3339Nano)
}

func mcpTaskStatus(status string) string {
	switch status {
	case "completed":
		return "completed"
	case "failed":
		return "failed"
	case "cancelled":
		return "cancelled"
	case "input_required":
		return "input_required"
	default:
		return "working"
	}
}

func mcpCreateTaskResult(jobID string, createdAt, updatedAt float64, status string) map[string]any {
	if updatedAt <= 0 {
		updatedAt = createdAt
	}
	return map[string]any{
		"resultType":     "task",
		"taskId":         jobID,
		"status":         mcpTaskStatus(status),
		"statusMessage":  "Bez Hands operation is running",
		"createdAt":      mcpTaskTime(createdAt),
		"lastUpdatedAt":  mcpTaskTime(updatedAt),
		"ttlMs":          mcpTaskTTLMS,
		"pollIntervalMs": mcpTaskPollIntervalMS,
	}
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			switch x := v.(type) {
			case string:
				if strings.TrimSpace(x) != "" {
					return strings.TrimSpace(x)
				}
			case fmt.Stringer:
				return x.String()
			}
		}
	}
	return ""
}

func mapValue(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func stringSlice(v any) []string {
	if items, ok := v.([]string); ok {
		return append([]string(nil), items...)
	}
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func queryDuration(r *http.Request, name string, def time.Duration) time.Duration {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil || v <= 0 {
		return def
	}
	return time.Duration(v) * time.Second
}

func boundedQueryDuration(r *http.Request, name string, max time.Duration) time.Duration {
	requested := queryDuration(r, name, max)
	if requested > max {
		return max
	}
	return requested
}

func timeoutFromReq(req map[string]any, def time.Duration) time.Duration {
	if v := intFromAny(req["timeout"]); v > 0 {
		return time.Duration(v) * time.Second
	}
	return def
}

func intFromString(v string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(v))
	return n
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	default:
		return 0
	}
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		x = strings.ToLower(strings.TrimSpace(x))
		return x == "1" || x == "true" || x == "yes" || x == "on"
	case float64:
		return x != 0
	default:
		return false
	}
}

func nowFloat() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func waitCond(c *sync.Cond, d time.Duration) {
	t := time.AfterFunc(d, func() {
		c.L.Lock()
		c.Broadcast()
		c.L.Unlock()
	})
	c.Wait()
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func spillFriendly(v any) any {
	// Keep Go hub responses compatible with the Python hub contract.  Actual
	// filesystem spilling can be added here without changing external JSON.
	return v
}

func (s *Server) origin(r *http.Request) string {
	if s.cfg.PublicOrigin != "" {
		return s.cfg.PublicOrigin
	}
	scheme := "http"
	if r != nil && (r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https") {
		scheme = "https"
	}
	host := ""
	if r != nil {
		host = r.Host
		if xf := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xf != "" {
			host = xf
		}
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return normalizePublicURL(scheme + "://" + strings.TrimRight(host, "/"))
}

func (s *Server) resource(r *http.Request) string {
	if s.cfg.MCPResource != "" && !isLoopbackPublicURL(s.cfg.MCPResource) {
		return s.cfg.MCPResource
	}
	if s.cfg.NodePublicURL != "" {
		return s.cfg.NodePublicURL
	}
	if s.cfg.MCPResource != "" {
		return s.cfg.MCPResource
	}
	return s.origin(r)
}

func isLoopbackPublicURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// OAuth discovery must describe the address the client connected to. Reflect
// only explicitly configured migration origins; arbitrary Host/forwarded
// headers must not change the resource or the canonical authorization server.
func (s *Server) oauthMetadataOrigin(r *http.Request) string {
	if r != nil {
		scheme := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		host := r.Host
		if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); forwarded != "" {
			host = forwarded
		}
		candidate := scheme + "://" + host
		for _, legacy := range s.cfg.LegacyPublicOrigins {
			if candidate == legacy {
				return legacy
			}
		}
	}
	origin := s.origin(r)
	if isLoopbackPublicURL(origin) && s.cfg.NodePublicURL != "" {
		return s.cfg.NodePublicURL
	}
	return origin
}

func (s *Server) oauthResourceMetadataURL(r *http.Request) string {
	return s.oauthMetadataOrigin(r) + "/.well-known/oauth-protected-resource"
}

func normalizePublicURLList(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		normalized := normalizePublicURL(value)
		if normalized == "" || seen[normalized] {
			continue
		}
		u, err := url.Parse(normalized)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			continue
		}
		seen[normalized] = true
		out = append(out, normalized)
	}
	return out
}

func parsePublicURLList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return normalizePublicURLList(strings.Split(raw, ","))
}

func publicURLMatchesAny(value string, allowed []string) bool {
	candidate := normalizePublicURL(value)
	if candidate == "" {
		return false
	}
	for _, expected := range allowed {
		if candidate == normalizePublicURL(expected) {
			return true
		}
	}
	return false
}

func (s *Server) acceptedPublicURLs(primary string) []string {
	values := []string{normalizePublicURL(primary)}
	values = append(values, s.cfg.LegacyPublicOrigins...)
	return normalizePublicURLList(values)
}

func (s *Server) acceptedOAuthResourceURLs(r *http.Request) []string {
	values := []string{s.resource(r), s.cfg.MCPResource, s.cfg.PublicOrigin, s.cfg.NodePublicURL}
	values = append(values, s.cfg.LegacyPublicOrigins...)
	return normalizePublicURLList(values)
}

func (s *Server) migrationEquivalentResource(left, right string) bool {
	l := normalizePublicURL(left)
	r := normalizePublicURL(right)
	if l == "" || r == "" {
		return false
	}
	if l == r {
		return true
	}
	allowed := s.acceptedPublicURLs(s.cfg.MCPResource)
	return publicURLMatchesAny(l, allowed) && publicURLMatchesAny(r, allowed)
}

// normalizePublicURL is the canonical issuer/audience/resource
// representation. It preserves an optional resource path while dropping
// values that cannot identify an OAuth protected resource.
func normalizePublicURL(value string) string {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return strings.TrimRight(raw, "/")
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		host += ":" + port
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = host
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return strings.TrimRight(u.String(), "/")
}

func (s *Server) oauthProtectedResource(w http.ResponseWriter, r *http.Request) {
	resource := s.resource(r)
	if origin := s.oauthMetadataOrigin(r); origin != s.origin(r) {
		resource = origin
	}
	// Legacy resource aliases may describe the resource the caller reached,
	// while OAuth endpoints remain on the canonical public origin.
	authorizationServer := s.origin(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":               resource,
		"authorization_servers":  []string{authorizationServer},
		"scopes_supported":       []string{"gptadmin.read", "gptadmin.inspect", "gptadmin.exec", "gptadmin.settings.read", "gptadmin.settings.write", "gptadmin.registry.read", "gptadmin.registry.manage", "gptadmin.update", "offline_access"},
		"resource_documentation": authorizationServer + "/",
	})
}

func (s *Server) oauthAuthorizationServer(w http.ResponseWriter, r *http.Request) {
	origin := s.oauthMetadataOrigin(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                origin,
		"authorization_endpoint":                origin + "/oauth/authorize",
		"token_endpoint":                        origin + "/oauth/token",
		"registration_endpoint":                 origin + "/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                      []string{"gptadmin.read", "gptadmin.inspect", "gptadmin.exec", "gptadmin.settings.read", "gptadmin.settings.write", "gptadmin.registry.read", "gptadmin.registry.manage", "gptadmin.update", "offline_access"},
	})
}

func (s *Server) oauthRegister(w http.ResponseWriter, r *http.Request) {
	if !s.authWriterHTTP(w) {
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var req map[string]any
	if err := readOAuthRegistrationJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client_metadata", "error_description": err.Error()})
		return
	}
	redirectURIs, err := oauthRedirectURIsFromRequest(req["redirect_uris"])
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client_metadata", "error_description": err.Error()})
		return
	}
	clientID := "gptadmin-" + newID()
	clientSecret := newID()
	s.mu.Lock()
	if len(s.oauthClients) >= oauthClientsMaxItems {
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable", "error_description": "OAuth client registry is full"})
		return
	}
	clientName := strings.TrimSpace(firstString(req, "client_name"))
	if len(clientName) > 128 {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client_metadata"})
		return
	}
	s.oauthClients[clientID] = oauthClientMetadata{ClientName: clientName, RedirectURIs: redirectURIs, CreatedAt: time.Now().Unix(), FirstGrant: true}
	if err := s.saveOAuthClientsStateLocked(); err != nil {
		delete(s.oauthClients, clientID)
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "server_error", "error_description": "failed to persist OAuth client metadata"})
		return
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  clientID,
		"client_secret":              clientSecret,
		"client_id_issued_at":        time.Now().Unix(),
		"client_secret_expires_at":   0,
		"redirect_uris":              redirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"code_challenge_methods":     []string{"S256"},
		"scope":                      "gptadmin.read gptadmin.exec offline_access",
	})
}

func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.oauthAuthorizeGet(w, r)
	case http.MethodPost:
		s.oauthAuthorizePost(w, r)
	default:
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
	}
}

func (s *Server) oauthAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	s.renderOAuthAuthorize(w, r, r.URL.Query(), "")
}

// renderOAuthAuthorize is the consent screens of /oauth/authorize. The owner
// asked for one order on every connect and reconnect: the password screen
// first, then the rights screen (current rights, editable), then the redirect
// with the code. A POST that is refused re-renders the rights screen with a
// Russian explanation instead of a JSON error.
func (s *Server) renderOAuthAuthorize(w http.ResponseWriter, r *http.Request, q url.Values, errMsg string) {
	redirectURI := q.Get("redirect_uri")
	resource := strings.TrimRight(q.Get("resource"), "/")
	if resource == "" {
		resource = s.resource(r)
	}
	registeredRedirect, registeredClient := s.oauthClientRedirectPolicy(q.Get("client_id"), redirectURI)
	if !registeredClient || !s.oauthRegistrationValid(q.Get("client_id")) {
		s.auditMissingOAuthRegistration(r)
		if r.Method == http.MethodGet && wantsHTML(r) && s.cfg.AdminPassword != "" {
			s.renderRegistrationRecovery(w, r, q, resource)
			return
		}
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_client", "error_description": "OAuth registration is missing; restore its verified registration or register again"})
		return
	}
	connectionID := q.Get("connection_id")
	if s.cfg.AdminPassword != "" && !s.authenticatedAdminCookie(r) {
		if connectionID != "" {
			writeOAuthJSON(w, oauthDiagnosticAuthorize, 403, map[string]any{"error": "access_denied"})
			return
		}
	}
	if connectionID != "" && !s.oauthConnectionBelongs(q.Get("client_id"), connectionID) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, 400, map[string]any{"error": "invalid_request", "error_description": "connection does not belong to this registration"})
		return
	}
	redirectAllowed := s.allowedRedirect(redirectURI) || (registeredClient && registeredRedirect && isHTTPSOAuthRedirect(redirectURI))
	if !redirectAllowed || !s.allowedResource(resource, r) {
		s.authAudit("oauth_authorize_denied", r, map[string]any{"reason": "invalid redirect_uri or resource", "redirect_uri": redirectURI, "resource": resource, "form": s.formForAudit(r)})
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": "invalid redirect_uri or resource"})
		return
	}
	if registeredClient && !registeredRedirect {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": "redirect_uri is not registered for client"})
		return
	}
	if s.effectiveBearerSecurityProfile().RequirePKCE && !validPKCEParameters(q.Get("code_challenge"), q.Get("code_challenge_method"), redirectURI) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": "invalid PKCE parameters"})
		return
	}
	hidden := ""
	for _, k := range []string{"client_id", "connection_id", "redirect_uri", "state", "scope", "code_challenge", "code_challenge_method", "resource"} {
		v := q.Get(k)
		if k == "resource" && v == "" {
			v = resource
		}
		hidden += `<input type="hidden" name="` + html.EscapeString(k) + `" value="` + html.EscapeString(v) + `">` + "\n"
	}
	scope := q.Get("scope")
	if scope == "" {
		scope = "gptadmin.read gptadmin.exec"
	}
	consentForm := q
	if q.Get("resource") == "" {
		consentForm = copyOAuthForm(q)
		consentForm.Set("resource", resource)
	}
	// A signed-in admin (SSO cookie) only confirms: one click, no password.
	// The POST then needs a token bound to these exact parameters, and the
	// Lax cookie is not sent on a cross-site POST, so a foreign page cannot
	// approve a connector on the admin's behalf.
	// Screen 1: without an administrator session the owner enters the
	// password; the POST starts the session and returns to this request.
	if s.cfg.AdminPassword != "" && !s.authenticatedAdminCookie(r) {
		s.renderOAuthPasswordPage(w, r, q, "")
		return
	}
	credentialField := `<label>Пароль владельца</label><input type="password" name="password" autofocus required autocomplete="current-password">`
	signedIn := s.authenticatedAdminCookie(r)
	if signedIn || s.cfg.AdminPassword == "" {
		credentialField = reconnectHidden("consent", s.oauthConsentToken(consentForm))
		if signedIn {
			credentialField += `<p class="muted">Вы вошли как владелец BezHands.</p>`
		}
	}
	selectedConnection := connectionID
	if connectionID == "" {
		connectionID = q.Get("client_id")
	}
	snapshot := s.snapshotOAuthConsent(connectionID)
	application := "Приложение"
	if registration := s.snapshotOAuthConsent(q.Get("client_id")); registration != nil && registration.client.ClientName != "" {
		application = registration.client.ClientName
	}
	if selectedConnection == "" && snapshot != nil && signedIn && oauthOnboardingPKCE(consentForm) {
		// A new binding never inherits the legacy registration's authority.
		snapshot.client = oauthClientMetadata{Role: "client", RedirectURIs: snapshot.client.RedirectURIs}
	}
	summary, controls := s.oauthConsentAccess(r, consentForm, scope, snapshot)
	heading, button := "Права нового подключения", "Подтвердить и подключить"
	if signedIn && selectedConnection != "" && snapshot != nil && oauthReconnectEligible(snapshot.client, consentForm) {
		controls, heading = s.oauthReconnectControls(r, consentForm, scope, snapshot), ""
	} else if selectedConnection == "" && signedIn && oauthOnboardingPKCE(consentForm) {
		alias := ""
		if r.Method == http.MethodPost {
			alias = r.PostForm.Get("connection_alias")
		}
		controls = `<label>Название подключения <input type="text" name="connection_alias" maxlength="80" placeholder="Например, рабочий чат" value="` + html.EscapeString(alias) + `"></label>` + controls + s.oauthConnectionOptions(q.Get("client_id"), consentForm)
	} else if selectedConnection == "" {
		controls = `<p class="muted">Этот способ подключения не создаёт отдельную запись с именем. Для имени подключитесь через современный OAuth-клиент.</p>` + controls
	}
	errorNote := ""
	if errMsg != "" {
		errorNote = `<p class="error" role="alert">` + html.EscapeString(errMsg) + `</p>`
	}
	page := `<!doctype html><html lang="ru"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Подключение к BezHands</title><style>body{font-family:system-ui,sans-serif;background:#070a12;color:#e5eefc;display:grid;place-items:center;min-height:100vh;margin:0}.card{max-width:560px;padding:28px;border:1px solid #1e293b;border-radius:24px;background:#0f1623}.hint{margin:16px 0;padding:12px 14px;border-radius:16px;background:rgba(56,189,248,.08);border:1px solid rgba(56,189,248,.18);color:#cbd5e1;line-height:1.45}input[type=password],button{width:100%;box-sizing:border-box;padding:14px;border-radius:14px;margin-top:10px}input[type=password],select,textarea{background:#111827;color:#fff;border:1px solid #334155}a{color:#7dd3fc}button{border:0;background:linear-gradient(135deg,#7c3aed,#06b6d4);color:#fff;font-weight:800}.muted{color:#94a3b8;overflow-wrap:anywhere}.error{color:#fca5a5}fieldset{margin:12px 0}fieldset label{display:block;margin:6px 0}textarea{width:100%;box-sizing:border-box}.rights{width:100%;border-collapse:collapse;font-size:14px;margin:10px 0}.rights td{padding:6px 0;border-bottom:1px solid #1e293b;vertical-align:top}.rights td:first-child{color:#94a3b8;width:180px}.rights tr:last-child td{border-bottom:0}.level{font-size:12px;color:#7dd3fc;text-transform:uppercase;letter-spacing:.06em;margin:16px 0 6px}.box.common{border:1px solid #7c3aed;border-radius:14px;margin:8px 0;padding:10px 14px}.rule .row{display:flex;align-items:center;flex-wrap:wrap;gap:6px;margin:8px 0;font-size:14px}.seg{display:inline-flex;border:1px solid #334155;border-radius:999px;overflow:hidden;margin-left:8px}.seg label{display:inline-block!important;padding:5px 12px;margin:0!important;font-size:13px;font-weight:400;cursor:pointer}.seg label:has(input:checked){background:#7c3aed;color:#fff}.seg input{position:absolute;opacity:0;width:0;height:0;margin:0}.seg input:disabled+*{opacity:.4}.seg label:has(input:disabled){opacity:.4;cursor:not-allowed}.folders{width:100%;box-sizing:border-box;margin-top:6px;padding:8px 10px;border-radius:10px;background:#0b111e;color:#fff;border:1px solid #334155;font:13px/1.4 ui-monospace,monospace;resize:vertical}.fold{border:1px solid #334155;border-radius:14px;margin:10px 0;padding:8px 12px}.fold>summary{cursor:pointer;font-weight:700}.fold .fold{margin:6px 0}.fold .muted{font-weight:400;font-size:13px}.os{font-weight:400;color:#94a3b8;font-size:13px}.inherited{padding:8px 0 4px 20px;color:#cbd5e1;font-size:14px;line-height:1.6}.fine{margin:8px 0!important}.own{padding:0 0 4px 20px}.save{display:block;margin:8px 0}.save input[type=text]{margin-left:8px;padding:6px 10px;border-radius:10px;background:#111827;color:#fff;border:1px solid #334155}.machine.excluded{opacity:.45}#rights-effect ul{margin:4px 0;padding-left:20px;line-height:1.55}#rights-effect li ul{list-style:none;padding-left:14px;color:#94a3b8}#rights-effect b{color:#fff}</style></head><body><main class="card"><h1>Подключение к BezHands</h1><p class="muted">Приложение подключается к BezHands с правами, которые вы подтвердите на этом экране.</p><p class="muted">Подключение: ` + html.EscapeString(q.Get("client_id")) + `</p><p class="muted">Возврат: ` + html.EscapeString(redirectURI) + `</p><p class="muted">Ресурс: ` + html.EscapeString(resource) + `</p>` + errorNote + `<form method="POST" action="/oauth/authorize">` + hidden + credentialField + controls + map[bool]string{true: `<h2>` + heading + `</h2><div class="hint" id="access-effect" aria-live="polite">` + summary + `</div>`}[heading != ""] + `<button type="submit">` + button + `</button></form></main></body></html>`
	page = strings.Replace(page, `</style>`, `body{place-items:start center;padding:24px 12px}.card{max-width:720px;width:100%;box-sizing:border-box}h1{font-size:22px;margin:0 0 6px}h2{font-size:17px;margin:22px 0 8px}fieldset{padding:12px 14px;border:1px solid #334155;border-radius:14px}label.choice{padding:10px 12px;border-radius:12px;border:1px solid #1e293b;cursor:pointer}label.choice:has(input:checked){border-color:#7c3aed;background:rgba(124,58,237,.12)}input[type=radio],input[type=checkbox]{accent-color:#7c3aed;width:17px;height:17px;vertical-align:-3px;margin-right:6px}.sub{margin:8px 0 4px 26px;padding:10px 12px;border-left:2px solid #7c3aed}select{max-width:100%;padding:10px;border-radius:12px}[hidden]{display:none!important}</style>`, 1)
	if strings.Contains(controls, `id="rights-tree"`) {
		page = strings.Replace(page, `<button type="submit">`, `<div class="hint" id="rights-effect" aria-live="polite"></div><button type="submit">`, 1)
	}
	page = strings.Replace(page, `</style>`, `.card{min-width:0;overflow-wrap:anywhere}fieldset{min-width:0}</style>`, 1)
	page = strings.Replace(page, `<p class="muted">Подключение: `+html.EscapeString(q.Get("client_id"))+`</p>`, `<p class="muted">Приложение: <b>`+html.EscapeString(application)+`</b></p>`, 1)
	page = strings.Replace(page, `<p class="muted">Приложение подключается к BezHands с правами, которые вы подтвердите на этом экране.</p>`, "", 1)
	page = strings.Replace(page, `</button></form></main>`, `</button></form><p class="muted">После подтверждения вы вернётесь в приложение; новые права начнут действовать сразу.</p></main>`, 1)
	page = strings.Replace(page, `</style>`, `.profile-select{display:block;width:100%;box-sizing:border-box;margin-top:6px}.choice small{display:block;margin-left:22px;color:#94a3b8;font-size:13px}p.muted{margin:6px 0;font-size:14px;overflow-wrap:anywhere}@media(max-width:480px){.card{padding:22px 20px}fieldset{padding:10px}.sub{margin-left:14px}h1{overflow-wrap:anywhere}}</style>`, 1)
	page = strings.Replace(page, `</body>`, oauthSubmitOnce+`</body>`, 1)
	setOAuthConsentHeaders(w)
	_, _ = w.Write([]byte(page))
}

func setOAuthConsentHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
}

// oauthConsentToken binds a cookie-session consent to one authorize request.
func (s *Server) oauthConsentToken(form url.Values) string {
	parts := []string{"oauth-consent"}
	for _, k := range []string{"client_id", "connection_id", "redirect_uri", "state", "scope", "code_challenge", "code_challenge_method", "resource"} {
		parts = append(parts, form.Get(k))
	}
	return base64.RawURLEncoding.EncodeToString(s.adminSessionMAC(strings.Join(parts, "\x00")))
}

func (s *Server) oauthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	if !s.authWriterHTTPWithResponse(w, func(w http.ResponseWriter, status int, fields map[string]any) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, status, fields)
	}) {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	if r.Form.Get("oauth_step") == oauthLoginStep {
		s.oauthAuthorizeLogin(w, r)
		return
	}
	sessionConsent := s.authenticatedAdminCookie(r) && hmac.Equal([]byte(r.Form.Get("consent")), []byte(s.oauthConsentToken(r.Form)))
	if !sessionConsent && !s.adminPasswordOK(r.Form.Get("password")) {
		s.authAudit("oauth_authorize_denied", r, map[string]any{"reason": "invalid password", "form": s.formForAudit(r)})
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusForbidden, map[string]any{"error": "access_denied", "error_description": "invalid password"})
		return
	}
	redirectURI := r.Form.Get("redirect_uri")
	resource := strings.TrimRight(r.Form.Get("resource"), "/")
	if resource == "" {
		resource = s.resource(r)
	}
	registeredRedirect, registeredClient := s.oauthClientRedirectPolicy(r.Form.Get("client_id"), redirectURI)
	if !registeredClient || !s.oauthRegistrationValid(r.Form.Get("client_id")) {
		s.auditMissingOAuthRegistration(r)
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_client", "error_description": "OAuth registration is missing; restore its verified registration or register again"})
		return
	}
	if sessionConsent && oauthOnboardingPKCE(r.Form) && !s.oauthConsentSameOrigin(r) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, 403, map[string]any{"error": "access_denied"})
		return
	}
	if (r.Form.Has("reconnect_action") || r.Form.Get("connection_id") != "") && (!sessionConsent || !oauthOnboardingPKCE(r.Form)) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, 403, map[string]any{"error": "access_denied"})
		return
	}
	if id := r.Form.Get("connection_id"); id != "" && !s.oauthConnectionBelongs(r.Form.Get("client_id"), id) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, 400, map[string]any{"error": "invalid_request"})
		return
	}
	redirectAllowed := s.allowedRedirect(redirectURI) || (registeredClient && registeredRedirect && isHTTPSOAuthRedirect(redirectURI))
	if !redirectAllowed || !s.allowedResource(resource, r) {
		s.authAudit("oauth_authorize_denied", r, map[string]any{"reason": "invalid redirect_uri or resource", "redirect_uri": redirectURI, "resource": resource, "form": s.formForAudit(r)})
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": "invalid redirect_uri or resource"})
		return
	}
	if registeredClient && !registeredRedirect {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": "redirect_uri is not registered for client"})
		return
	}
	if s.effectiveBearerSecurityProfile().RequirePKCE && !validPKCEParameters(r.Form.Get("code_challenge"), r.Form.Get("code_challenge_method"), redirectURI) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusBadRequest, map[string]any{"error": "invalid_request", "error_description": "invalid PKCE parameters"})
		return
	}
	sent := &oauthSubmission{}
	if key := oauthSubmissionKey(r.Form); key != "" {
		if sent = s.claimOAuthSubmission(w, r, key); sent == nil {
			return
		}
		defer s.settleOAuthSubmission(key, sent)
	}
	code := newID()
	scope := r.Form.Get("scope")
	if scope == "" {
		scope = "gptadmin.read gptadmin.exec"
	}
	var firstGrant bool
	var grant *oauthOnboardingGrant
	var reconnect *oauthReconnectChoice
	var err error
	connectionID := r.Form.Get("connection_id")
	if r.Form.Has("reconnect_action") != (connectionID != "") {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, 403, map[string]any{"error": "access_denied"})
		return
	}
	if connectionID == "" && sessionConsent && oauthOnboardingPKCE(r.Form) {
		connectionID = oauthBindingPrefix + newID()
	}
	if r.Form.Has("reconnect_action") {
		reconnect, err = s.oauthReconnectPost(w, r, scope, sessionConsent)
		if err == nil && reconnect == nil {
			return // The reviewed permissions are displayed before issuing a code.
		}
	} else {
		firstGrant, grant, err = s.oauthOnboardingConsent(r, sessionConsent, scope)
	}
	alias := ""
	if err == nil && connectionID != "" && reconnect == nil {
		alias, err = normalizeOAuthConnectionAlias(r.PostForm.Get("connection_alias"), connectionID)
	}
	if err != nil {
		// Live 2026-12-11: this refusal was the only consent answer that left
		// no audit event, so the failed reconnect could not be read back.
		s.authAudit("oauth_authorize_denied", r, map[string]any{"reason": err.Error(), "form": s.formForAudit(r)})
		if wantsHTML(r) {
			s.renderOAuthAuthorize(w, r, copyOAuthForm(r.Form), oauthDenialText(err))
			return
		}
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusForbidden, map[string]any{"error": "access_denied", "error_description": err.Error()})
		return
	}
	s.mu.Lock()
	if reconnect != nil && !s.useOAuthReconnectChoiceLocked(reconnect) {
		s.mu.Unlock()
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusForbidden, map[string]any{"error": "access_denied", "error_description": "reconnect choice expired, already used, or busy"})
		return
	}
	s.oauthCodes[code] = oauthCode{Created: time.Now(), Challenge: r.Form.Get("code_challenge"), ClientID: r.Form.Get("client_id"), ConnectionID: connectionID, Alias: alias, RedirectURI: redirectURI, Resource: resource, Scope: scope, State: r.Form.Get("state"), FirstGrant: firstGrant, Onboarding: grant, Reconnect: reconnect}
	loc := redirectURI
	sep := "?"
	if strings.Contains(loc, "?") {
		sep = "&"
	}
	loc += sep + url.Values{"code": {code}, "state": {r.Form.Get("state")}}.Encode()
	sent.code, sent.location, sent.issued = code, loc, time.Now()
	s.addAuditLocked("oauth_code_issued", map[string]any{"client_id": r.Form.Get("client_id"), "resource": resource})
	s.mu.Unlock()
	s.authAudit("oauth_authorize_ok", r, map[string]any{"client_id": r.Form.Get("client_id"), "redirect_uri": redirectURI, "resource": resource, "scope": scope, "code": s.secretForAudit(code), "form": s.formForAudit(r)})
	http.Redirect(w, r, loc, http.StatusFound)
}

func (s *Server) oauthToken(w http.ResponseWriter, r *http.Request) {
	if !s.authWriterHTTPWithResponse(w, func(w http.ResponseWriter, status int, fields map[string]any) {
		writeOAuthJSON(w, oauthDiagnosticToken, status, fields)
	}) {
		return
	}
	if r.Method != http.MethodPost {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	grantType := strings.TrimSpace(r.Form.Get("grant_type"))
	if grantType != "" && grantType != "authorization_code" && grantType != "refresh_token" {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
		return
	}
	if path := s.managedMCPStatePath(); path != "" {
		// Reauthorization and rotation share a lock across Hubs using the same
		// state directory, including the consent check before replacing a grant.
		if err := withAccessStateLock(path+".oauth-grant", func() error {
			s.oauthTokenGrant(w, r, grantType)
			return nil
		}); err != nil {
			writeOAuthJSON(w, oauthDiagnosticToken, http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable"})
		}
		return
	}
	s.oauthGrantMu.Lock()
	defer s.oauthGrantMu.Unlock()
	s.oauthTokenGrant(w, r, grantType)
}

func (s *Server) oauthTokenGrant(w http.ResponseWriter, r *http.Request, grantType string) {
	if grantType == "refresh_token" {
		s.oauthRefreshToken(w, r)
		return
	}
	code := r.Form.Get("code")
	data, ok, endExchange := s.takeOAuthCode(code)
	connected := false
	defer func() { endExchange(connected) }()
	resource := strings.TrimRight(r.Form.Get("resource"), "/")
	if resource == "" {
		resource = data.Resource
	}
	if !ok || time.Since(data.Created) > oauthCodeLifetime || !s.allowedResource(resource, r) || !s.migrationEquivalentResource(data.Resource, resource) {
		s.authAudit("oauth_token_denied", r, map[string]any{"reason": "code not found, expired, or resource mismatch", "resource": resource, "stored_resource": data.Resource, "code_found": ok, "form": s.formForAudit(r)})
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "code not found, expired, or resource mismatch"})
		return
	}
	clientID, clientIDOK := oauthTokenClientID(r)
	if !clientIDOK || clientID != data.ClientID || !oauthRedirectMatches(data.RedirectURI, r.Form.Get("redirect_uri")) {
		s.authAudit("oauth_token_denied", r, map[string]any{"reason": "client or redirect mismatch", "client_id": data.ClientID, "form": s.formForAudit(r)})
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "client or redirect mismatch"})
		return
	}
	if s.effectiveBearerSecurityProfile().RequirePKCE && data.Challenge != "" && !pkceOK(r.Form.Get("code_verifier"), data.Challenge) {
		s.authAudit("oauth_token_denied", r, map[string]any{"reason": "PKCE verification failed", "client_id": data.ClientID, "resource": resource, "form": s.formForAudit(r)})
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "PKCE verification failed"})
		return
	}
	if (data.Onboarding != nil || data.Reconnect != nil || data.ConnectionID != "") && (data.RedirectURI != r.Form.Get("redirect_uri") || !pkceOK(r.Form.Get("code_verifier"), data.Challenge)) {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "connection access approval requires the exact redirect and PKCE verifier"})
		return
	}
	complete := s.completeOAuthOnboarding
	var replacement *oauthRefreshReplacement
	exactRedirect := data.RedirectURI == r.Form.Get("redirect_uri") && pkceOK(r.Form.Get("code_verifier"), data.Challenge)
	if data.Reconnect != nil {
		var err error
		replacement, err = s.prepareOAuthRefreshReplacement(data, resource)
		if err != nil {
			writeOAuthJSON(w, oauthDiagnosticToken, 400, map[string]any{"error": "invalid_grant", "error_description": "Grant lineage unavailable; authorize a new connection"})
			return
		}
		complete = s.completeOAuthReconnect
	}
	if err := complete(data); err != nil {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": err.Error()})
		return
	}
	redirect := ""
	if exactRedirect {
		redirect = data.RedirectURI
	}
	refreshToken, refreshRecord, err := s.issueOAuthConnectionRefresh(data, resource, redirect, replacement)
	if err != nil {
		if errors.Is(err, errOAuthRefreshAmbiguous) || errors.Is(err, errAccessStateConflict) {
			writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "refresh authorization changed; restart authorization"})
			return
		}
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	token, err := s.issueOAuthConnectionToken(refreshRecord)
	if err != nil {
		writeOAuthAccessIssueFailure(w, err)
		return
	}
	connected = true
	s.mu.Lock()
	s.addAuditLocked("oauth_token_issued", map[string]any{"client_id": data.ClientID, "scope": data.Scope, "resource": resource})
	s.mu.Unlock()
	s.authAudit("oauth_token_ok", r, map[string]any{"client_id": data.ClientID, "scope": data.Scope, "resource": resource, "access_token": s.secretForAudit(token), "jwt_claims": decodeJWTClaimsUnverified(token), "form": s.formForAudit(r)})
	writeOAuthJSON(w, oauthDiagnosticToken, http.StatusOK, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": 43200, "refresh_token": refreshToken, "refresh_token_expires_in": refreshRecord.ExpiresAt - s.now().Unix()})
}

// oauthTokenClientID accepts the two OAuth token endpoint client-identification
// forms advertised by discovery: client_id in the form, or HTTP Basic. If both
// are supplied, they must name the same client.
func oauthTokenClientID(r *http.Request) (string, bool) {
	formClientID := strings.TrimSpace(r.Form.Get("client_id"))
	basicClientID, _, hasBasic := r.BasicAuth()
	if !hasBasic {
		return formClientID, true
	}
	if formClientID != "" && formClientID != basicClientID {
		return "", false
	}
	return basicClientID, true
}

// Native OAuth clients bind a loopback callback before opening the browser.
// The operating system may choose a different ephemeral port for the token
// exchange, while the callback path, client, authorization code, and PKCE
// verifier remain bound. Keep exact matching for every non-loopback redirect.
func oauthRedirectMatches(issued, requested string) bool {
	if issued == requested {
		return true
	}
	left, err := url.Parse(issued)
	if err != nil {
		return false
	}
	right, err := url.Parse(requested)
	if err != nil {
		return false
	}
	if isHTTPSOAuthRedirect(issued) && isHTTPSOAuthRedirect(requested) {
		return true
	}
	return left.Scheme == "http" && right.Scheme == "http" &&
		left.Hostname() == "127.0.0.1" && right.Hostname() == "127.0.0.1" &&
		left.EscapedPath() == right.EscapedPath() && left.RawQuery == right.RawQuery &&
		left.User == nil && right.User == nil && left.Fragment == "" && right.Fragment == ""
}

// oauthRefreshToken rotates a durable OAuth refresh credential and returns a
// short-lived access JWT. Refresh credentials are node-stored digests so a
// Hub restart and OAuth signing-key change do not erase client authorization.
func (s *Server) oauthRefreshToken(w http.ResponseWriter, r *http.Request) {
	resource := strings.TrimRight(r.Form.Get("resource"), "/")
	clientID, validClient := oauthTokenClientID(r)
	if !validClient {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "client identification mismatch"})
		return
	}
	refreshToken := strings.TrimSpace(r.Form.Get("refresh_token"))
	record, lookupErr := s.lookupOAuthRefresh(refreshToken, clientID, resource)
	if errors.Is(lookupErr, errOAuthClientStateUnavailable) {
		writeOAuthAccessIssueFailure(w, lookupErr)
		return
	}
	if lookupErr != nil {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "refresh token is invalid, expired, or belongs to a different client"})
		return
	}
	accessToken, err := s.issueOAuthConnectionToken(record)
	if err != nil {
		writeOAuthAccessIssueFailure(w, err)
		return
	}
	newRefreshToken, newRecord, err := newOAuthRefreshToken(record.ClientID, record.Audience, record.Scope, s.now())
	if err != nil {
		writeOAuthJSON(w, oauthDiagnosticToken, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if err := s.commitOAuthRefresh(refreshToken, record, &newRecord); err != nil {
		writeOAuthAccessIssueFailure(w, err)
		return
	}
	s.authAudit("oauth_refresh_ok", r, map[string]any{"client_id": record.ClientID, "resource": record.Audience, "scope": record.Scope, "refresh_token": s.secretForAudit(refreshToken)})
	writeOAuthJSON(w, oauthDiagnosticToken, http.StatusOK, map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 43200, "refresh_token": newRefreshToken, "refresh_token_expires_in": newRecord.ExpiresAt - s.now().Unix()})
}

func (s *Server) issueOAuthAccessToken(clientID, resource, scope string) (string, error) {
	return s.issueOAuthConnectionToken(managedMCPToken{ClientID: clientID, Audience: resource, Scope: scope})
}
func (s *Server) issueOAuthConnectionToken(record managedMCPToken) (string, error) {
	clientID, resource, scope := record.ClientID, record.Audience, record.Scope
	connectionID := record.OAuthBindingID
	if connectionID == "" {
		connectionID = clientID
	}
	now := s.now()
	claims := map[string]any{"sub": "admin", "scope": scope, "client_id": clientID, "iss": strings.TrimRight(s.cfg.PublicOrigin, "/"), "aud": resource, "resource": resource, "exp": now.Add(12 * time.Hour).Unix(), "iat": now.Unix(), "kid": s.jwtKeyID()}
	if claims["iss"] == "" {
		claims["iss"] = resource
	}
	s.mu.Lock()
	stateErr := s.refreshOAuthClientsStateLocked()
	client, exists := s.oauthClients[connectionID]
	s.mu.Unlock()
	if stateErr != nil {
		return "", fmt.Errorf("%w: %v", errOAuthClientStateUnavailable, stateErr)
	}
	if !exists || client.Revoked || client.FirstGrant || (connectionID != clientID && (client.RegistrationID != clientID || !s.oauthRegistrationValid(clientID))) {
		return "", errOAuthConnectionInactive
	}
	if id := stableManagedConnectionID(record); id != "" {
		claims["connection_id"] = id
	}
	if connectionID != clientID {
		claims["oauth_binding_id"] = connectionID
	}
	if client.ProfileID != "" {
		claims["profile_id"] = client.ProfileID
	}
	if client.Onboarded {
		claims["oauth_onboarded"] = true
	}
	return s.signConnectionJWT(claims)
}

func (s *Server) issueOAuthRefreshToken(clientID, resource, scope string) (string, managedMCPToken, error) {
	return s.issueOAuthRefreshGrant(clientID, resource, scope, "", nil)
}

func (s *Server) issueOAuthRefreshGrant(clientID, resource, scope, redirect string, replacement *oauthRefreshReplacement) (string, managedMCPToken, error) {
	token, record, err := newOAuthRefreshToken(clientID, resource, scope, s.now())
	if err != nil {
		return "", managedMCPToken{}, err
	}
	s.mu.Lock()
	if redirect != "" && slices.Contains(s.oauthClients[clientID].RedirectURIs, redirect) {
		record.OAuthRedirectDigest = oauthRefreshRedirectDigest(redirect)
	}
	err = s.saveOAuthRefreshGrantLocked(record, replacement)
	s.mu.Unlock()
	if err != nil {
		return "", managedMCPToken{}, err
	}
	return token, record, nil
}

func newOAuthRefreshToken(clientID, resource, scope string, now time.Time) (string, managedMCPToken, error) {
	return oauthRefreshWithID(newID(), clientID, resource, scope, now)
}

func oauthRefreshWithID(id, clientID, resource, scope string, now time.Time) (string, managedMCPToken, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", managedMCPToken{}, err
	}
	record := managedMCPToken{ID: id, ClientID: clientID, TokenKind: "oauth_refresh", Audience: resource, Scope: scope, IssuedAt: now.Unix(), ExpiresAt: now.AddDate(5, 0, 0).Unix()}
	token := "gptr_" + record.ID + "_" + base64.RawURLEncoding.EncodeToString(secret)
	digest := sha256.Sum256([]byte(token))
	record.TokenDigest = hex.EncodeToString(digest[:])
	return token, record, nil
}

func (s *Server) oauthRefreshTokenRecord(token, clientID, resource string) (managedMCPToken, bool) {
	record, err := s.lookupOAuthRefresh(token, clientID, resource)
	return record, err == nil
}

func (s *Server) lookupOAuthRefresh(token, clientID, resource string) (managedMCPToken, error) {
	parts := strings.SplitN(token, "_", 3)
	if len(parts) != 3 || parts[0] != "gptr" || parts[1] == "" || parts[2] == "" || clientID == "" {
		return managedMCPToken{}, errOAuthConnectionInactive
	}
	digest := sha256.Sum256([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshManagedMCPStateLocked() != nil || s.refreshOAuthClientsStateLocked() != nil {
		return managedMCPToken{}, errOAuthClientStateUnavailable
	}
	if s.oauthClients[clientID].Revoked || s.oauthClients[clientID].FirstGrant {
		return managedMCPToken{}, errOAuthConnectionInactive
	}
	if s.learnRefreshesLocked(clientID) != nil {
		return managedMCPToken{}, errOAuthClientStateUnavailable
	}
	now := s.now().Unix()
	record, ok := s.managedMCP[parts[1]]
	if record.ID != parts[1] {
		return managedMCPToken{}, errOAuthConnectionInactive
	}
	if record.OAuthBindingID != "" {
		c, exists := s.oauthClients[record.OAuthBindingID]
		if !exists || c.Revoked || c.RegistrationID != clientID || record.OAuthBindingID != oauthBindingPrefix+stableManagedConnectionID(record) {
			return managedMCPToken{}, errOAuthConnectionInactive
		}
	}
	if !ok || record.TokenKind != "oauth_refresh" || record.RevokedAt != 0 || record.ExpiresAt <= now || record.ClientID != clientID || (resource != "" && !s.migrationEquivalentResource(record.Audience, resource)) || record.TokenDigest == "" || !hmac.Equal([]byte(record.TokenDigest), []byte(hex.EncodeToString(digest[:]))) {
		return managedMCPToken{}, errOAuthConnectionInactive
	}
	return record, nil
}

func (s *Server) rotateOAuthRefreshToken(token string, oldRecord, newRecord managedMCPToken) bool {
	return s.commitOAuthRefresh(token, oldRecord, &newRecord) == nil
}

func (s *Server) commitOAuthRefresh(token string, oldRecord managedMCPToken, newRecord *managedMCPToken) error {
	digest := sha256.Sum256([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshManagedMCPStateLocked() != nil || s.refreshOAuthClientsStateLocked() != nil || s.authWriteErrorLocked() != nil {
		return errOAuthClientStateUnavailable
	}
	now := s.now().Unix()
	stored, ok := s.managedMCP[oldRecord.ID]
	if !ok || stored.TokenKind != "oauth_refresh" || stored.RevokedAt != 0 || stored.ExpiresAt <= now || stored.TokenDigest == "" || !hmac.Equal([]byte(stored.TokenDigest), []byte(hex.EncodeToString(digest[:]))) {
		return errOAuthConnectionInactive
	}
	client := s.oauthClients[stored.ClientID]
	if client.Revoked || client.FirstGrant || stored.OAuthBindingID != oldRecord.OAuthBindingID || stored.ClientID != oldRecord.ClientID || stored.Scope != oldRecord.Scope || stored.Audience != oldRecord.Audience {
		return errOAuthConnectionInactive
	}
	if stored.OAuthBindingID != "" {
		binding, exists := s.oauthClients[stored.OAuthBindingID]
		if !exists || binding.Revoked || binding.FirstGrant || binding.RegistrationID != stored.ClientID || stored.OAuthBindingID != oauthBindingPrefix+stableManagedConnectionID(stored) {
			return errOAuthConnectionInactive
		}
	}
	if _, exists := s.managedMCP[newRecord.ID]; exists {
		return errOAuthClientStateUnavailable
	}
	stored.RevokedAt = now
	stored.TokenValue = ""
	newRecord.OAuthRedirectDigest = stored.OAuthRedirectDigest
	newRecord.ConnectionID = stableManagedConnectionID(stored)
	newRecord.OAuthBindingID = stored.OAuthBindingID
	// Two refreshes within one second must still have an order on other Hubs.
	newRecord.IssuedAt = max(newRecord.IssuedAt, stored.IssuedAt+1)
	s.managedMCP[stored.ID] = stored
	s.managedMCP[newRecord.ID] = *newRecord
	if err := s.saveManagedMCPStateLocked(); err != nil {
		return errOAuthClientStateUnavailable
	}
	s.shareRefresh(*newRecord)
	return nil
}

func agentSlug(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	var b strings.Builder
	lastDash := false
	for _, r := range v {
		if r >= 'A' && r <= 'Z' {
			r = r + ('a' - 'A')
		}
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func compactSlug(v string) string {
	return strings.ReplaceAll(agentSlug(v), "-", "")
}

// resolveExposedAgent maps one relay slug to exactly one exposed agent.
// Bare agent names are shared by child MCPs across hosts (every mesh member
// runs a child literally named "grepmesh"), so a name-only match must never
// beat the assigned slug, and among name matches a child whose parent shell
// is live wins over one on a shell that stopped polling. Map iteration order
// must not decide routing: without this, /server/<name>/mcp randomly lands
// on a dead shell's queue and the caller stalls for the full tool timeout.
func (s *Server) resolveExposedAgent(slug string) (Agent, bool) {
	slug, _ = url.PathUnescape(strings.Trim(slug, "/"))
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return Agent{}, false
	}
	want := agentSlug(slug)
	wantCompact := compactSlug(slug)
	s.mu.Lock()
	defer s.mu.Unlock()
	if target, bound := s.validPublicBindingsLocked()[want]; bound {
		id, valid := target.(string)
		if !valid {
			return Agent{}, false
		}
		for _, agent := range s.publicAgentsLocked(nil) {
			if agent.AgentID != id {
				continue
			}
			parent := s.agents[firstString(agent.Meta, "parent_server_id")]
			if parent != nil && (parent.Status == "disabled" || parent.Status == "awaiting_approval") {
				return Agent{}, false
			}
			if agent.Status != "disabled" && agent.Status != "awaiting_approval" {
				return agent, true
			}
		}
		return Agent{}, false
	}
	type slugCandidate struct {
		agent Agent
		score int
	}
	var exact, byName []slugCandidate
	for _, a := range s.publicAgentsLocked(nil) {
		if strings.EqualFold(slug, a.AgentID) || want == agentSlug(a.AgentID) || wantCompact == compactSlug(a.AgentID) {
			exact = append(exact, slugCandidate{a, 100})
			continue
		}
		if assigned := exposedAgentSlug(a); assigned != "" && (strings.EqualFold(slug, assigned) || want == agentSlug(assigned)) {
			exact = append(exact, slugCandidate{a, 90})
			continue
		}
		if isChildMCPAgent(a) {
			qualified := agentSlug(firstString(a.Meta, "parent_server_id")) + "-" + agentSlug(firstString(a.Meta, "child_ref"))
			if qualified != "" && (strings.EqualFold(slug, qualified) || want == qualified || wantCompact == compactSlug(qualified)) {
				exact = append(exact, slugCandidate{a, 80})
				continue
			}
		}
		if isChildMCPAgent(a) {
			// Keep previously issued bare child-ref URLs as liveness-ranked aliases.
			ref := firstString(a.Meta, "child_ref")
			if ref != "" && (strings.EqualFold(slug, ref) || want == agentSlug(ref) || wantCompact == compactSlug(ref)) {
				byName = append(byName, slugCandidate{a, s.slugLivenessScore(a)})
				continue
			}
		}
		if strings.EqualFold(slug, a.Name) || want == agentSlug(a.Name) || wantCompact == compactSlug(a.Name) {
			byName = append(byName, slugCandidate{a, s.slugLivenessScore(a)})
		}
	}
	pick := func(list []slugCandidate) (Agent, bool) {
		if len(list) == 0 {
			return Agent{}, false
		}
		best := list[0]
		for _, c := range list[1:] {
			if c.score > best.score || (c.score == best.score && c.agent.AgentID < best.agent.AgentID) {
				best = c
			}
		}
		return best.agent, true
	}
	if a, ok := pick(exact); ok {
		return a, true
	}
	return pick(byName)
}

// slugLivenessScore prefers a child whose parent shell is currently polling;
// standalone agents score by their own status.
func (s *Server) slugLivenessScore(a Agent) int {
	if !isChildMCPAgent(a) {
		if strings.EqualFold(a.Status, "online") {
			return 40
		}
		return 10
	}
	parent := s.agents[firstString(a.Meta, "parent_server_id")]
	if parent == nil {
		if strings.EqualFold(a.Status, "online") {
			return 40
		}
		return 10
	}
	if strings.EqualFold(parent.Status, "online") {
		return 40
	}
	return 10
}

func (s *Server) agentCopiesLocked() []Agent {
	agents := make([]Agent, 0, len(s.agents))
	for _, a := range s.agents {
		if a == nil {
			continue
		}
		cp := *a
		agents = append(agents, cp)
	}
	return agents
}

func parseAgentPath(p string) (slug, tail string, ok bool) {
	rest := strings.TrimPrefix(strings.TrimPrefix(p, "/server/"), "/agent/")
	if rest == p || rest == "" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return "", "", false
	}
	tail = ""
	if len(parts) > 1 {
		tail = strings.Join(parts[1:], "/")
	}
	return parts[0], tail, true
}

func (s *Server) serverMCPEndpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "authorization, content-type")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	slug, tail, ok := parseAgentPath(r.URL.Path)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "missing agent slug"})
		return
	}
	agent, ok := s.resolveExposedAgent(slug)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown exposed MCP agent", "slug": slug})
		return
	}
	if tail != "" && tail != "mcp" && tail != "card" && tail != "health" && !strings.HasPrefix(tail, "actions/") {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "unknown server endpoint", "endpoint": tail})
		return
	}
	if tail == "actions/openapi.yaml" || tail == "actions/openapi.yml" || tail == "actions/openapi.json" {
		s.serverActionsOpenAPI(w, r, agent)
		return
	}
	if tail == "" || tail == "mcp" {
		w.Header().Set("MCP-Protocol-Version", connectionProtocol(strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))))
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "authorization, content-type, MCP-Protocol-Version, Mcp-Method, Mcp-Name")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if !s.mcpAuth(w, r) {
		return
	}
	if !agentOwnerProfileAllowed(r, agent) {
		writeJSON(w, http.StatusForbidden, connectionOwnerRPCError())
		return
	}
	if tail == "card" {
		writeJSON(w, http.StatusOK, s.agentCard(r, agent))
		return
	}
	if tail == "health" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": agent.Status == "online" || agent.AgentID == "hub", "server_id": agent.AgentID, "status": agent.Status})
		return
	}
	if strings.HasPrefix(tail, "actions/tools/") {
		s.serverActionToolCall(w, r, agent, tail)
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.agentCard(r, agent))
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var body map[string]any
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": err.Error()}})
		return
	}
	if headerErr := validateMCP20260728RoutingHeaders(r, body); headerErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": body["id"], "error": headerErr})
		return
	}
	if firstString(body, "method") == "subscriptions/listen" && isMCP20260728Request(r, body) {
		if !agentOwnerConnectionAllowed(r, agent) {
			writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": body["id"], "error": connectionOwnerRPCError()})
			return
		}
		if _, managed := r.Context().Value(connectionContextKey{}).(connectionScope); managed {
			writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": body["id"], "error": map[string]any{"code": -32601, "message": "managed child connection supports tools and resources only"}})
			return
		}
		s.serveTaskSubscription(w, r, body, agent.AgentID)
		return
	}
	w, r, answered := withProgressStream(w, r, body)
	defer answered()
	result, rpcErr, noContent := s.agentMCPJSONRPC(r, agent, body)
	if firstString(body, "method") == "initialize" {
		if protocol := firstString(mapValue(result), "protocolVersion"); protocol != "" {
			w.Header().Set("MCP-Protocol-Version", protocol)
		}
	}
	if noContent {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": body["id"]}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		if isMCP20260728Request(r, body) {
			result = withMCPServerResultMeta(result, "gptadmin-server-"+exposedAgentSlug(agent), BuildVersion)
		}
		resp["result"] = result
	}
	writeJSON(w, http.StatusOK, secretMarkHintForRPC(firstString(body, "method"), firstString(mapValue(body["params"]), "name"), s.maskOutput(r, resp, false)))
}

// agentMCPEndpoint is a deprecated compatibility alias for old pinned MCP URLs.
func (s *Server) agentMCPEndpoint(w http.ResponseWriter, r *http.Request) {
	s.serverMCPEndpoint(w, r)
}

func (s *Server) agentCard(r *http.Request, agent Agent) map[string]any {
	slug := exposedAgentSlug(agent)
	path := "/server/" + slug + "/mcp"
	return map[string]any{
		"ok":                  true,
		"server_id":           agent.AgentID,
		"name":                agent.Name,
		"kind":                agent.Kind,
		"transport":           agent.Transport,
		"status":              agent.Status,
		"slug":                slug,
		"mcp_path":            path,
		"mcp_endpoint":        s.origin(r) + path,
		"auth":                map[string]any{"bearer": true, "oauth": true},
		"tools_endpoint":      path,
		"drop_in_replacement": true,
	}
}

func (s *Server) serverActionsOpenAPI(w http.ResponseWriter, r *http.Request, agent Agent) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	if firstString(agent.Meta, "owner_profile_id") != "" {
		// This legacy schema endpoint has no initialize/DELETE lifecycle. Do
		// not allocate an unscoped personal upstream just to render OpenAPI.
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "personal MCP schema requires tools/list on its managed /connection endpoint"})
		return
	}
	result, rpcErr := s.agentToolsList(agent)
	if rpcErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"detail": "failed to list MCP server tools", "server_id": agent.AgentID, "error": rpcErr})
		return
	}
	tools := mcpToolsFromResult(result)
	slug := exposedAgentSlug(agent)
	if slug == "" {
		slug = agentSlug(agent.Name)
	}
	body := buildServerActionsOpenAPI(s.origin(r), slug, agent, tools)
	ct := "application/yaml; charset=utf-8"
	if strings.HasSuffix(r.URL.Path, ".json") {
		ct = "application/json; charset=utf-8"
		body = buildServerActionsOpenAPIJSON(s.origin(r), slug, agent, tools)
	}
	b := []byte(body)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (s *Server) serverActionToolCall(w http.ResponseWriter, r *http.Request, agent Agent, tail string) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	toolName, _ := url.PathUnescape(strings.TrimPrefix(tail, "actions/tools/"))
	toolName = strings.Trim(toolName, "/")
	if toolName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "missing tool name"})
		return
	}
	args := map[string]any{}
	if r.Body != nil && r.ContentLength != 0 {
		if err := readJSON(r, &args); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
			return
		}
	}
	if agent.AgentID == "hub" && (toolName == "execute" || toolName == "callMcpTool" || toolName == "call_mcp_tool") {
		var err error
		args, err = s.resolveExecutionReference(r, args)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	var authErr error
	if agent.AgentID == "hub" {
		authErr = s.authorizePublicFacade(r, toolName, args)
	} else {
		// The args-aware gate: a rule that names one action must not be
		// satisfied by the presence of the tool alone.
		authErr = authorizeToolAction(r, agent.AgentID, toolName, args)
	}
	if authErr != nil {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": authErr.Error()})
		return
	}
	r = requestWithInstructionContext(r, args)
	var failure map[string]any
	if agent.AgentID == "hub" {
		failure = s.requireFacadeInstructionContext(r, toolName, args)
		args = withoutInstructionContext(args)
	} else {
		failure = s.requireInstructionContext(r, agent.AgentID, toolName)
	}
	if failure != nil {
		writeJSON(w, http.StatusPreconditionRequired, failure)
		return
	}
	permit, admitted := s.beginNodeSubmissionPermit(agent.AgentID, toolName)
	if !admitted {
		s.writeNodeDrainFailure(w, r.URL.Path, nil, agent.AgentID, "")
		return
	}
	defer permit.close()
	callArgs, approvalID := approvalArguments(args)
	if approvalResponse, blocked := s.approvalGate(r, agent.AgentID, toolName, callArgs, approvalID); blocked {
		writeJSON(w, http.StatusPreconditionRequired, approvalResponse)
		return
	}
	if budgetResponse, blocked := s.boundedAutonomousGate(r, agent.AgentID, toolName, args); blocked {
		writeJSON(w, http.StatusTooManyRequests, budgetResponse)
		return
	}
	result, rpcErr := s.agentToolCall(r, agent, toolName, callArgs, permit)
	if rpcErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"server_id": agent.AgentID, "tool_name": toolName, "status": "failed", "error": rpcErr})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"server_id": agent.AgentID, "tool_name": toolName, "status": "completed", "response": result})
}

func mcpToolsFromResult(v any) []map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := m["tools"]
	if !ok {
		return nil
	}
	switch items := raw.(type) {
	case []map[string]any:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			out = append(out, item)
		}
		return out
	case []any:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if tool, ok := item.(map[string]any); ok {
				out = append(out, tool)
			}
		}
		return out
	default:
		return nil
	}
}

func buildServerActionsOpenAPI(origin, slug string, agent Agent, tools []map[string]any) string {
	var b strings.Builder
	serverPath := "/server/" + slug + "/actions/tools/"
	b.WriteString("openapi: 3.1.0\n")
	b.WriteString("info:\n")
	b.WriteString("  title: " + yamlQuote("Bez Hands proxy for "+agent.Name) + "\n")
	b.WriteString("  version: \"1.0.0\"\n")
	b.WriteString("  description: " + yamlQuote("OpenAPI action proxy generated from MCP tools/list for one Bez Hands MCP server: "+agent.AgentID) + "\n")
	b.WriteString("servers:\n")
	b.WriteString("  - url: " + yamlQuote(origin) + "\n")
	b.WriteString("security:\n")
	b.WriteString("  - bearerAuth: []\n")
	b.WriteString("paths:\n")
	if len(tools) == 0 {
		b.WriteString("  {}\n")
	} else {
		used := map[string]int{}
		for _, tool := range tools {
			name := firstString(tool, "name")
			if name == "" {
				continue
			}
			opID := openAPIActionOperationID(name, used)
			desc := firstString(tool, "description", "title")
			if desc == "" {
				desc = "Call MCP tool " + name
			}
			schema := openAPIActionInputSchema(tool)
			b.WriteString("  " + yamlQuote(serverPath+url.PathEscape(name)) + ":\n")
			b.WriteString("    post:\n")
			b.WriteString("      operationId: " + yamlQuote(opID) + "\n")
			b.WriteString("      summary: " + yamlQuote(name) + "\n")
			b.WriteString("      description: " + yamlQuote(desc) + "\n")
			b.WriteString("      requestBody:\n")
			b.WriteString("        required: true\n")
			b.WriteString("        content:\n")
			b.WriteString("          application/json:\n")
			b.WriteString("            schema: " + compactJSON(schema) + "\n")
			b.WriteString("      responses:\n")
			b.WriteString("        \"200\":\n")
			b.WriteString("          description: MCP tool result\n")
			b.WriteString("          content:\n")
			b.WriteString("            application/json:\n")
			b.WriteString("              schema: {\"type\":\"object\",\"additionalProperties\":true}\n")
		}
	}
	b.WriteString("components:\n")
	b.WriteString("  securitySchemes:\n")
	b.WriteString("    bearerAuth:\n")
	b.WriteString("      type: http\n")
	b.WriteString("      scheme: bearer\n")
	return b.String()
}

func buildServerActionsOpenAPIJSON(origin, slug string, agent Agent, tools []map[string]any) string {
	paths := map[string]any{}
	used := map[string]int{}
	for _, tool := range tools {
		name := firstString(tool, "name")
		if name == "" {
			continue
		}
		desc := firstString(tool, "description", "title")
		if desc == "" {
			desc = "Call MCP tool " + name
		}
		paths["/server/"+slug+"/actions/tools/"+url.PathEscape(name)] = map[string]any{"post": map[string]any{
			"operationId": openAPIActionOperationID(name, used),
			"summary":     name,
			"description": desc,
			"requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": openAPIActionInputSchema(tool)}}},
			"responses":   map[string]any{"200": map[string]any{"description": "MCP tool result", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object", "additionalProperties": true}}}}},
		}}
	}
	payload := map[string]any{
		"openapi":    "3.1.0",
		"info":       map[string]any{"title": "Bez Hands proxy for " + agent.Name, "version": "1.0.0", "description": "OpenAPI action proxy generated from MCP tools/list for one Bez Hands MCP server: " + agent.AgentID},
		"servers":    []map[string]any{{"url": origin}},
		"security":   []map[string]any{{"bearerAuth": []any{}}},
		"paths":      paths,
		"components": map[string]any{"securitySchemes": map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"}}},
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "{}\n"
	}
	return string(b) + "\n"
}

func openAPIActionInputSchema(tool map[string]any) map[string]any {
	if schema, ok := tool["inputSchema"].(map[string]any); ok && schema != nil {
		return schema
	}
	if schema, ok := tool["input_schema"].(map[string]any); ok && schema != nil {
		return schema
	}
	return map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": true}
}

func openAPIActionOperationID(name string, used map[string]int) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		out = "call_tool"
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "call_" + out
	}
	used[out]++
	if used[out] > 1 {
		return out + "_" + strconv.Itoa(used[out])
	}
	return out
}

func yamlQuote(v string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `""`
	}
	return string(b)
}

func compactJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"type":"object","additionalProperties":true}`
	}
	return string(b)
}

func (s *Server) agentMCPJSONRPC(r *http.Request, agent Agent, body map[string]any) (any, any, bool) {
	if !agentOwnerConnectionAllowed(r, agent) {
		return nil, connectionOwnerRPCError(), false
	}
	method := firstString(body, "method")
	if _, managed := r.Context().Value(connectionContextKey{}).(connectionScope); managed {
		switch method {
		case "initialize", "notifications/initialized", "notifications/cancelled", "tools/list", "tools/call", "resources/list", "resources/templates/list", "resources/read":
		case "ping":
			releaseAuthAdmission(r)
			return map[string]any{}, nil, false
		default:
			releaseAuthAdmission(r)
			return nil, map[string]any{"code": -32601, "message": "managed child connection supports tools and resources only"}, false
		}
	}
	if method == "initialize" || method == "server/discover" || !isChildMCPAgent(agent) && (method == "prompts/list" || method == "prompts/get") {
		releaseAuthAdmission(r)
	}
	params := mapValue(body["params"])
	r = requestWithCallerChat(requestWithInstructionContext(r, params), params)
	switch method {
	case "server/discover":
		if agent.AgentID == "hub" || strings.HasPrefix(agent.AgentID, "shell:") || strings.HasPrefix(agent.AgentID, "file:") || strings.HasPrefix(agent.AgentID, "control:") || isVirtualMCPAgent(agent) || isChildMCPAgent(agent) {
			result := mcpDiscoverResult("gptadmin-server-"+exposedAgentSlug(agent), BuildVersion)
			if isChildMCPAgent(agent) {
				mapValue(result["capabilities"])["completions"] = map[string]any{}
			}
			if agent.AgentID == "hub" {
				result["instructions"] = agentMap
			} else if s.cfg.InstructionContextRequired {
				result["instructions"] = instructionBootstrapHint
			}
			return catalogResultForVersion(result, method, isMCP20260728Request(r, body), 30000, "private"), nil, false
		}
		jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, method, params, requestTraceID(r), requestTraceParent(r))
		result, rpcErr := unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
		if m, ok := result.(map[string]any); rpcErr == nil && ok {
			result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), 30000, "private")
		}
		return result, rpcErr, false
	case "initialize":
		// Legacy compatibility shim for pre-2026-07-28 MCP clients.
		if agent.AgentID == "hub" || strings.HasPrefix(agent.AgentID, "shell:") || strings.HasPrefix(agent.AgentID, "file:") || strings.HasPrefix(agent.AgentID, "control:") || isVirtualMCPAgent(agent) || isChildMCPAgent(agent) {
			instructions := agentMap
			if agent.AgentID != "hub" {
				instructions = s.startupInstructionsTextForRequest(r)
			}
			capabilities := map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "prompts": map[string]any{}, "extensions": map[string]any{mcpAppsExtension: map[string]any{}}}
			if isChildMCPAgent(agent) {
				capabilities["completions"] = map[string]any{}
			}
			return map[string]any{"protocolVersion": connectionProtocol(firstString(params, "protocolVersion")), "capabilities": capabilities, "serverInfo": map[string]any{"name": "gptadmin-server-" + exposedAgentSlug(agent), "version": BuildVersion}, "instructions": instructions}, nil, false
		}
		jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, method, params, requestTraceID(r), requestTraceParent(r))
		result, rpcErr := unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
		return result, rpcErr, false
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil, true
	case "tools/list":
		result, err := s.agentToolsListForRequest(r, agent)
		if err == nil {
			if m, ok := result.(map[string]any); ok {
				if fullDetailRequested(params["detail"]) {
					target := agent.AgentID
					if isChildMCPAgent(agent) {
						target = "child"
					}
					m = cloneMap(m)
					m["tools"] = effectschema.ForTarget(target, mcpToolsFromResult(m))
				}
				result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), 30000, "private")
			}
		}
		return result, err, false
	case "tools/call":
		name := firstString(params, "name")
		args := mapValue(params["arguments"])
		if name == "" {
			return nil, map[string]any{"code": -32602, "message": "tool name is required"}, false
		}
		if isChildMCPAgent(agent) {
			args = nativeChildContinuation(params, args)
		}
		if agent.AgentID == "hub" {
			if id := virtualMCPToolID(name); id != "" {
				return nil, map[string]any{"code": -32601, "message": "tool is exposed only by the optional virtual MCP " + id}, false
			}
		}
		if agent.AgentID == "hub" && (name == "execute" || name == "callMcpTool" || name == "call_mcp_tool") {
			var err error
			args, err = s.resolveExecutionReference(r, args)
			if err != nil {
				return nil, map[string]any{"code": -32602, "message": err.Error()}, false
			}
		}
		meta := mapValue(params["_meta"])
		if _, present := meta["com.gptadmin/sealedLocalOriginalV1"]; present {
			// Reserve this marker before any generic argument decoding. The
			// local rehearsal codec is not a native authorization contract.
			return nil, map[string]any{"code": -32602, "message": "sealed local original is not supported on native MCP", "data": map[string]any{"executed": false}}, false
		}
		args, signed, envelopeErr := nativeIngressArguments(meta, args, strings.HasPrefix(agent.AgentID, "shell:") && name == "shell_exec")
		if envelopeErr != nil {
			return nil, map[string]any{"code": -32602, "message": envelopeErr.Error(), "data": map[string]any{"executed": false}}, false
		}
		var authErr error
		if agent.AgentID == "hub" {
			authErr = s.authorizePublicFacade(r, name, args)
		} else {
			// The args-aware gate: a rule that names one action must not be
			// satisfied by the presence of the tool alone.
			authErr = authorizeToolAction(r, agent.AgentID, name, args)
		}
		if authErr != nil {
			return nil, map[string]any{"code": -32003, "message": authErr.Error()}, false
		}
		if agent.AgentID == "hub" {
			var err error
			if name == "execute" || name == "callMcpTool" || name == "call_mcp_tool" {
				args, err = s.resolveExecutionReference(r, args)
				if err != nil {
					return nil, map[string]any{"code": -32602, "message": err.Error()}, false
				}
			}
			r = requestWithInstructionContext(r, args)
			if failure := s.requireFacadeInstructionContext(r, name, args); failure != nil {
				return mcpToolResult(failure), nil, false
			}
			args = withoutInstructionContext(args)
		} else if failure := s.requireInstructionContext(r, agent.AgentID, name); failure != nil {
			return mcpToolResult(failure), nil, false
		}
		// The catalog binds this child to one physical owner; never
		// accept a delayed child write on the writer after that owner
		// has advertised its enrolled drain.
		if s.orderedChildWriteFenced(agent) {
			return nil, map[string]any{"code": -32000, "message": nodeDrainRetryDetail,
				"data": map[string]any{"retryable": true, "executed": false, "owner_target": agent.AgentID}}, false
		}
		permit, admitted := s.beginNodeSubmissionPermit(agent.AgentID, name)
		if !admitted {
			return nil, map[string]any{"code": -32000, "message": nodeDrainRetryDetail, "data": map[string]any{"retryable": true, "executed": false, "owner_target": agent.AgentID}}, false
		}
		defer permit.close()
		asTask := mcpTasksOptedIn(params)
		shellExec := strings.HasPrefix(agent.AgentID, "shell:") && name == "shell_exec"
		if _, requested := meta[nativeOperationSequenceField]; requested {
			if !shellExec || offlineShellMCP(r) {
				return nil, map[string]any{"code": -32602, "message": "operationSequence is only supported on the opted-in native shell_exec route", "data": map[string]any{"executed": false}}, false
			}
			claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
			s.mu.Lock()
			machine := s.taskMachineIdentityLocked(agent.AgentID)
			s.membershipMu.Lock()
			verified := s.sequenceExecutorIdentityBothLocked(agent.AgentID, machine)
			selector := firstString(meta, nativeSequenceAdmissionSelectorField)
			caller := taskCallerFromRequest(r)
			selectorAllowed := s.sequenceAdmissionBindings.matches(selector, agent.AgentID, verified, caller) &&
				(selector == "" || s.signedRouteBothLocked(signed, selector, agent.AgentID, verified, caller))
			s.membershipMu.Unlock()
			s.mu.Unlock()
			if verified == "" || !selectorAllowed {
				return nil, map[string]any{"code": -32000, "message": "sequenced operation executor is not verified for admission", "data": map[string]any{"code": sequenceExecutorUnverified, "executed": false}}, false
			}
			binding, err := nativeOperationSequence(meta, claims, s.cfg.OperationSequenceV1, agent.AgentID, machine)
			if err != nil {
				return nil, map[string]any{"code": -32602, "message": err.Error(), "data": map[string]any{"executed": false}}, false
			}
			binding.signed = signed
			r = r.WithContext(context.WithValue(r.Context(), nativeOperationSequenceKey{}, binding))
		}
		if shellExec || asTask && isChildMCPAgent(agent) {
			key := firstString(meta, "com.gptadmin/idempotencyKey")
			if shellExec {
				claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
				var err error
				key, err = nativeOperationKey(meta, claims)
				if _, sequenced := meta[nativeOperationSequenceField]; err == nil && !sequenced && operationNumberTooOld(key, time.Now()) {
					err = errOperationNumberTooOld
				}
				if err != nil {
					return nil, map[string]any{"code": -32602, "message": err.Error(), "data": map[string]any{"executed": false}}, false
				}
			}
			raw, status := s.executeMCPTool(r, agent.AgentID, name, args, asTask, s.cfg.DefaultTimeout, key, permit)
			if status == http.StatusPreconditionRequired && firstString(raw, "status") == "approval_required" {
				// Deferred legacy approval tasks cannot recover the sequenced
				// envelope. Keep approval explicit on the original request.
				_, sequenced := meta[nativeOperationSequenceField]
				if asTask && shellExec && !sequenced {
					callArgs, _ := approvalArguments(args)
					return s.createApprovalShellTask(r, agent.AgentID, name, callArgs, raw), nil, false
				}
				return nil, map[string]any{"code": -32004, "message": "approval required", "data": raw}, false
			}
			if status >= 400 {
				return mcpToolResult(raw), nil, false
			}
			if asTask {
				if taskResult := s.mcpTaskResultFromPayload(raw, params); taskResult != nil {
					return taskResult, nil, false
				}
				return mcpToolResult(raw), nil, false
			}
			result, err := unwrapMCPUpstream(raw)
			return result, err, false
		}
		callArgs, approvalID := approvalArguments(args)
		if approvalResponse, blocked := s.approvalGate(r, agent.AgentID, name, callArgs, approvalID); blocked {
			return nil, map[string]any{"code": -32004, "message": "approval required", "data": approvalResponse}, false
		}
		if budgetResponse, blocked := s.boundedAutonomousGate(r, agent.AgentID, name, args); blocked {
			return nil, map[string]any{"code": -32005, "message": "bounded autonomous budget exhausted", "data": budgetResponse}, false
		}
		result, err := s.agentToolCall(r, agent, name, callArgs, permit)
		if err == nil {
			if taskResult := s.mcpTaskResultFromPayload(result, params); taskResult != nil {
				return taskResult, nil, false
			}
			if m, ok := result.(map[string]any); ok && isChildMCPAgent(agent) {
				result = s.presentChildResult(r, agent, name, params, isMCP20260728Request(r, body), m)
			}
		}
		return result, err, false
	case "resources/list", "resources/templates/list":
		if scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope); ok && isChildMCPAgent(agent) {
			releaseAuthAdmission(r)
			if !profileAllowsTarget(r, agent.AgentID) {
				return nil, map[string]any{"code": -32003, "message": "access profile denies this resource target"}, false
			}
			forward := map[string]any{}
			if value, exists := params["cursor"]; exists {
				cursor, valid := value.(string)
				if !valid || len(cursor) > 1024 {
					return nil, map[string]any{"code": -32602, "message": "invalid resource cursor"}, false
				}
				forward["cursor"] = cursor
			}
			if scope.AppsMeta != nil {
				forward["_meta"] = scope.AppsMeta
			}
			result, err := s.childMCPResourceRequest(r, agent, method, forward)
			if m, ok := result.(map[string]any); err == nil && ok {
				result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), 0, "private")
			}
			return result, err, false
		}
		if method == "resources/templates/list" && isChildMCPAgent(agent) {
			result, err := s.childFeatureRequest(r, agent, method, params, isMCP20260728Request(r, body))
			return result, err, false
		}
		if method == "resources/templates/list" {
			return nil, map[string]any{"code": -32601, "message": "resource templates are not supported on this endpoint"}, false
		}
		result, err := s.agentResourcesList(r, agent)
		if err == nil {
			if m, ok := result.(map[string]any); ok {
				ttl := 30000
				if agent.AgentID == "hub" {
					ttl = 0
				}
				result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), ttl, "private")
			}
		}
		return result, err, false
	case "resources/read":
		uri := firstString(params, "uri")
		if uri == "" {
			return nil, map[string]any{"code": -32602, "message": "resource uri is required"}, false
		}
		if scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope); ok && scope.AppsMeta != nil && isChildMCPAgent(agent) && !strings.HasPrefix(uri, "gptadmin://") {
			releaseAuthAdmission(r)
			if !profileAllowsTarget(r, agent.AgentID) {
				return nil, map[string]any{"code": -32003, "message": "access profile denies this resource target"}, false
			}
			result, err := s.childMCPResourceRequest(r, agent, method, map[string]any{"uri": uri, "_meta": scope.AppsMeta})
			if m, ok := result.(map[string]any); err == nil && ok {
				result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), 0, "private")
			}
			return result, err, false
		}
		result, err := s.agentResourceRead(r, agent, uri)
		if err == nil {
			if m, ok := result.(map[string]any); ok {
				ttl := 5000
				if isMCPSchemaResourceURI(uri) {
					ttl = 0
				}
				result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), ttl, "private")
			}
		}
		return result, err, false
	case "prompts/list", "prompts/get", "completion/complete":
		if isChildMCPAgent(agent) {
			result, err := s.childFeatureRequest(r, agent, method, params, isMCP20260728Request(r, body))
			return result, err, false
		}
		if method == "completion/complete" {
			return nil, map[string]any{"code": -32601, "message": "method not found"}, false
		}
		if method == "prompts/get" {
			result, err := s.agentPromptGet(agent, params, r)
			if m, ok := result.(map[string]any); err == nil && ok {
				result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), 0, "private")
			}
			return result, err, false
		}
		result, err := s.agentPromptsList(agent, r)
		if err == nil {
			if m, ok := result.(map[string]any); ok {
				result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), 30000, "private")
			}
		}
		return result, err, false
	case "tasks/get":
		if !mcpTasksOptedIn(params) {
			return nil, mcpTasksCapabilityError(isMCP20260728Request(r, body)), false
		}
		result, err := s.mcpTaskGetForRequest(r, firstString(params, "taskId"), agent.AgentID)
		if m, ok := result.(map[string]any); ok && err == nil && isChildMCPAgent(agent) {
			result = s.childTaskGet(r, agent, params, m)
		}
		return result, err, false
	case "tasks/cancel":
		if !mcpTasksOptedIn(params) {
			return nil, mcpTasksCapabilityError(isMCP20260728Request(r, body)), false
		}
		task, err := s.mcpTaskGetForRequest(r, firstString(params, "taskId"), agent.AgentID)
		if err != nil {
			return nil, err, false
		}
		if isChildMCPAgent(agent) {
			if err, waited := s.childTaskContinue(r, agent, mapValue(task), nil, true); waited {
				return map[string]any{"resultType": "complete"}, err, false
			}
		}
		result, err := s.mcpTaskCancelForRequest(r, firstString(params, "taskId"), agent.AgentID, nil)
		return result, err, false
	case "tasks/update":
		if !mcpTasksOptedIn(params) {
			return nil, mcpTasksCapabilityError(isMCP20260728Request(r, body)), false
		}
		if isChildMCPAgent(agent) {
			task, err := s.mcpTaskGetForRequest(r, firstString(params, "taskId"), agent.AgentID)
			if err != nil {
				return nil, err, false
			}
			if err, waited := s.childTaskContinue(r, agent, mapValue(task), mapValue(params["inputResponses"]), false); waited {
				return map[string]any{"resultType": "complete"}, err, false
			}
		}
		result, err := s.mcpTaskUpdate(r, firstString(params, "taskId"), mapValue(params["inputResponses"]), agent.AgentID)
		return result, err, false
	default:
		return nil, map[string]any{"code": -32601, "message": "method not found"}, false
	}
}

func (s *Server) agentToolsList(agent Agent, requests ...*http.Request) (any, any) {
	var r *http.Request
	if len(requests) > 0 {
		r = requests[0]
	}
	if agent.AgentID == "hub" {
		return map[string]any{"tools": appsSDKTools()}, nil
	}
	if isVirtualMCPAgent(agent) {
		return map[string]any{"tools": virtualMCPTools(agent)}, nil
	}
	if strings.HasPrefix(agent.AgentID, "shell:") {
		return map[string]any{"tools": shellTools()}, nil
	}
	if strings.HasPrefix(agent.AgentID, "file:") {
		return map[string]any{"tools": fileToolsForAgent(agent)}, nil
	}
	if strings.HasPrefix(agent.AgentID, "control:") {
		return map[string]any{"tools": controlTools(agent.AgentID)}, nil
	}
	if isChildMCPAgent(agent) {
		parent := firstString(agent.Meta, "parent_server_id")
		ref := firstString(agent.Meta, "child_ref")
		raw := s.callShellToolWithTraceParent(parent, "mcp_tools", map[string]any{"ref": ref}, false, s.cfg.DefaultTimeout, "", "")
		if firstString(raw, "status") == "failed" || truthy(raw["background"]) {
			return unwrapMCPUpstream(raw)
		}
		tools := childMCPTools(raw)
		if isLogicalBrowserAgent(agent) {
			tools = hideBrowserRetargetTool(tools)
		}
		return map[string]any{"tools": tools}, nil
	}
	jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, "tools/list", map[string]any{}, requestTraceID(r), requestTraceParent(r))
	return unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
}

func (s *Server) agentToolsListForRequest(r *http.Request, agent Agent) (any, any) {
	if !agentOwnerConnectionAllowed(r, agent) {
		return nil, connectionOwnerRPCError()
	}
	releaseAuthAdmission(r)
	if isChildMCPAgent(agent) {
		if !profileAllowsTarget(r, agent.AgentID) {
			return nil, map[string]any{"code": -32003, "message": "access profile denies this target"}
		}
		parent := firstString(agent.Meta, "parent_server_id")
		// Managed personal sessions use their dedicated owner-session transport.
		// For ordinary child discovery, ask the owning Node using the original
		// bearer and the child target, so its policy is independently enforced.
		if isLogicalBrowserAgent(agent) || firstString(agent.Meta, "owner_profile_id") == "" {
			s.mu.Lock()
			local := s.localExecutors[parent] != nil
			s.mu.Unlock()
			if local {
				result := s.directChildSchemaForRequest(r, agent)
				if firstString(result, "status") != "completed" {
					return nil, map[string]any{"code": -32000, "message": "Child schema owner unavailable. On the root Bez Hands connection run discover with this child name, then list its tools with ro on control:<host> using mcp_tools({ref}). To diagnose, run ro: " + childDiagnostic(parent, firstString(agent.Meta, "child_ref")), "data": result["error"]}
				}
				return mapValue(result["response"]), nil
			}
			peerTarget := agent.AgentID
			if isLogicalBrowserAgent(agent) {
				peerTarget = "mcp:" + parent + ":" + firstString(agent.Meta, "child_ref")
			}
			payload, marshalErr := json.Marshal(map[string]any{"target": peerTarget, "detail": "full"})
			if marshalErr != nil {
				return nil, map[string]any{"code": -32602, "message": "invalid child target"}
			}
			peer := httptest.NewRecorder()
			if s.forwardNodePeerRequest(peer, r, parent, payload, "/mcp-relay/tools") {
				var reply map[string]any
				if json.Unmarshal(peer.Body.Bytes(), &reply) != nil || peer.Code >= 400 || firstString(reply, "status") != "completed" {
					return nil, map[string]any{"code": -32000, "message": "Child schema owner unavailable. On the root Bez Hands connection run discover with this child name, then list its tools with ro on control:<host> using mcp_tools({ref}). To diagnose, run ro: " + childDiagnostic(parent, firstString(agent.Meta, "child_ref")), "data": reply}
				}
				response := mapValue(reply["response"])
				if isLogicalBrowserAgent(agent) {
					tools := hideBrowserRetargetTool(searchChildToolMaps(response["tools"]))
					return map[string]any{"tools": toolsForRequest(r, agent.AgentID, tools)}, nil
				}
				return response, nil
			}
			if isLogicalBrowserAgent(agent) {
				return nil, map[string]any{"code": -32000, "message": "Browser owner Node is unavailable"}
			}
		}
		args := childConnectionArguments(r, agent, map[string]any{"ref": firstString(agent.Meta, "child_ref")})
		if scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope); ok && scope.AppsMeta != nil {
			args["_mcp_apps_meta"] = scope.AppsMeta
		}
		raw := s.callShellToolWithTraceParent(parent, "mcp_tools", args, false, s.cfg.DefaultTimeout, requestTraceID(r), requestTraceParent(r))
		if firstString(raw, "status") == "failed" || truthy(raw["background"]) {
			return unwrapMCPUpstream(raw)
		}
		tools := childMCPTools(raw)
		if isLogicalBrowserAgent(agent) {
			tools = hideBrowserRetargetTool(tools)
		}
		return map[string]any{"tools": toolsForRequest(r, agent.AgentID, tools)}, nil
	}
	if requestAccessMode(r) != accessModeReadonly {
		return s.agentToolsList(agent, r)
	}
	if agent.AgentID == "hub" {
		return map[string]any{"tools": withReadOnlyExecTool(r, withoutExecuteFacade(r, appsSDKToolsForRequest(r)))}, nil
	}
	if isVirtualMCPAgent(agent) {
		return map[string]any{"tools": s.virtualMCPToolsForRequest(r, agent)}, nil
	}
	if strings.HasPrefix(agent.AgentID, "shell:") {
		return map[string]any{"tools": toolsForRequest(r, agent.AgentID, shellTools())}, nil
	}
	if strings.HasPrefix(agent.AgentID, "file:") {
		return map[string]any{"tools": toolsForRequest(r, agent.AgentID, fileToolsForAgent(agent))}, nil
	}
	if strings.HasPrefix(agent.AgentID, "control:") {
		return map[string]any{"tools": toolsForRequest(r, agent.AgentID, controlTools(agent.AgentID))}, nil
	}
	if isChildMCPAgent(agent) {
		result, err := s.agentToolsList(agent, r)
		if err != nil {
			return nil, err
		}
		return result, nil
	}
	return map[string]any{"tools": []map[string]any{}}, nil
}

func (s *Server) agentToolCall(r *http.Request, agent Agent, name string, args map[string]any, permits ...*nodeSubmissionPermit) (any, any) {
	if agent.AgentID == "hub" && (name == "execute" || name == "callMcpTool" || name == "call_mcp_tool") {
		var err error
		args, err = s.resolveExecutionReference(r, args)
		if err != nil {
			return nil, map[string]any{"code": -32602, "message": err.Error()}
		}
	}
	var failure map[string]any
	if agent.AgentID == "hub" {
		r = requestWithInstructionContext(r, args)
		failure = s.requireFacadeInstructionContext(r, name, args)
		args = withoutInstructionContext(args)
	} else {
		failure = s.requireInstructionContext(r, agent.AgentID, name)
	}
	if failure != nil {
		return mcpToolResult(failure), nil
	}
	if !agentOwnerConnectionAllowed(r, agent) || s.authorizeMCPConnectionOwner(r, agent.AgentID, name, args) != nil {
		return nil, connectionOwnerRPCError()
	}
	releaseSubmission, admitted := s.beginPermittedNodeSubmission(agent.AgentID, name, permits...)
	if !admitted {
		return nil, map[string]any{"code": -32000, "message": nodeDrainRetryDetail, "data": map[string]any{"retryable": true, "executed": false, "owner_target": agent.AgentID}}
	}
	defer releaseSubmission()
	if agent.AgentID != "hub" {
		releaseAuthAdmission(r)
	}
	if agent.AgentID == "hub" {
		if name == "resource_receipt" {
			return mcpToolResult(s.appsSDKResourceReceipt(r, firstString(args, "uri"))), nil
		}
		return mcpToolResult(s.appsSDKCallForRequest(r, name, args)), nil
	}
	if strings.HasPrefix(agent.AgentID, "control:") {
		if agent.AgentID == "control:hub" {
			if name == "control_catalog" {
				return s.controlCatalog(r, agent.AgentID, firstString(args, "section")), nil
			}
			return mcpToolResult(s.appsSDKCallForRequest(r, name, args)), nil
		}
		backing := "shell:" + strings.TrimPrefix(agent.AgentID, "control:")
		if !containsString(controlToolNames(), name) {
			return nil, map[string]any{"code": -32601, "message": "tool is not exposed by control target"}
		}
		if err := s.authorizeMCPConnectionOwner(r, backing, name, args); err != nil {
			return nil, connectionOwnerRPCError()
		}
		if name == "control_catalog" {
			return s.controlCatalog(r, agent.AgentID, firstString(args, "section")), nil
		}
		return unwrapMCPUpstream(s.callShellToolWithTraceParent(backing, name, s.shellConnectionArguments(r, backing, name, args), false, s.cfg.DefaultTimeout, requestTraceID(r), requestTraceParent(r)))
	}
	if isVirtualMCPAgent(agent) {
		return s.callVirtualMCPTool(r, agent, name, args)
	}
	if strings.HasPrefix(agent.AgentID, "shell:") {
		return unwrapMCPUpstream(s.callShellToolWithTraceParent(agent.AgentID, name, s.shellConnectionArguments(r, agent.AgentID, name, args), false, s.cfg.DefaultTimeout, requestTraceID(r), requestTraceParent(r)))
	}
	if strings.HasPrefix(agent.AgentID, "file:") {
		if !fileToolAllowed(name) {
			return nil, map[string]any{"code": -32601, "message": "tool is not exposed by file target"}
		}
		backing := "shell:" + strings.TrimPrefix(agent.AgentID, "file:")
		raw := s.callShellToolWithTraceParent(backing, name, args, false, s.cfg.DefaultTimeout, requestTraceID(r), requestTraceParent(r))
		raw["server_id"] = agent.AgentID
		return unwrapMCPUpstream(raw)
	}
	if isChildMCPAgent(agent) {
		if isLogicalBrowserAgent(agent) && name == "set_remote" {
			return nil, map[string]any{"code": -32601, "message": "browser retargeting is disabled"}
		}
		parent := firstString(agent.Meta, "parent_server_id")
		ref := firstString(agent.Meta, "child_ref")
		// Route the original child target to its owning Node before falling back
		// to the local legacy queue. The destination reauthorizes the same
		// bearer against the child target and connection owner.
		peerTarget := agent.AgentID
		if isLogicalBrowserAgent(agent) {
			peerTarget = "mcp:" + parent + ":" + ref
		}
		peerBody, marshalErr := json.Marshal(map[string]any{"target": peerTarget, "tool": name, "arguments": args})
		if marshalErr != nil {
			return nil, map[string]any{"code": -32602, "message": "invalid child arguments"}
		}
		peer := httptest.NewRecorder()
		var raw map[string]any
		if s.forwardNodePeerCall(peer, r, parent, peerBody) {
			if json.Unmarshal(peer.Body.Bytes(), &raw) != nil || raw == nil {
				return nil, map[string]any{"code": -32000, "message": "invalid node peer receipt"}
			}
			if peer.Code >= 400 {
				raw["status"] = "failed"
			}
			if firstString(raw, "status") == "failed" {
				return unwrapMCPUpstream(raw)
			}
			if firstString(raw, "status") != "completed" || truthy(raw["background"]) {
				return nil, map[string]any{"code": -32001, "message": "upstream MCP call is still running", "data": raw}
			}
			if result, ok := raw["result"]; ok {
				if payload := mapValue(result); len(sliceValue(payload["content"])) > 0 {
					return normalizeMCPUpstreamResult(payload), nil
				}
				wrapped := mcpToolResult(result)
				if truthy(mapValue(result)["isError"]) {
					wrapped["isError"] = true
				}
				return wrapped, nil
			}
			return nil, map[string]any{"code": -32000, "message": "node peer receipt missing result"}
		} else {
			if isLogicalBrowserAgent(agent) {
				return nil, map[string]any{"code": -32000, "message": "Browser owner Node is unavailable"}
			}
			childArgs := childConnectionArguments(r, agent, map[string]any{
				"ref": ref, "name": name, "arguments": args,
			})
			if scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope); ok && scope.AppsMeta != nil {
				childArgs["_mcp_apps_meta"] = scope.AppsMeta
			}
			raw = s.callShellToolWithReceiptTargetForRequest(r, parent, agent.AgentID, "mcp_call", childArgs, false, s.cfg.DefaultTimeout, requestTraceID(r), requestTraceParent(r), nil, nil)
		}
		if firstString(raw, "status") == "failed" || truthy(raw["background"]) {
			return unwrapMCPUpstream(raw)
		}
		child := childMCPResponse(raw)
		if result := mapValue(child["result"]); len(result) > 0 {
			return result, nil
		}
		return child, nil
	}
	jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, "tools/call", map[string]any{"name": name, "arguments": args}, requestTraceID(r), requestTraceParent(r))
	return unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
}

func (s *Server) agentResourcesList(r *http.Request, agent Agent) (any, any) {
	if !agentOwnerConnectionAllowed(r, agent) {
		return nil, connectionOwnerRPCError()
	}
	releaseAuthAdmission(r)
	if agent.AgentID == "hub" {
		return s.appsSDKResourcesListForRequest(r), nil
	}
	if !profileAllowsTarget(r, agent.AgentID) {
		return nil, map[string]any{"code": -32003, "message": "access profile denies this resource target"}
	}
	if isVirtualMCPAgent(agent) {
		return map[string]any{"resources": []any{}}, nil
	}
	if isChildMCPAgent(agent) {
		return s.childMCPResourceRequest(r, agent, "resources/list", nil)
	}
	if strings.HasPrefix(agent.AgentID, "shell:") {
		return map[string]any{"resources": []map[string]any{
			{"uri": startupInstructionsResourceURI, "name": "Bez Hands startup instructions", "mimeType": "text/markdown"},
			{"uri": "gptadmin://server/" + agentSlug(agent.AgentID), "name": agent.Name + " card", "mimeType": "application/json"},
		}}, nil
	}
	if !hasCapability(agent, "resources/list") {
		return map[string]any{"resources": []map[string]any{{"uri": "gptadmin://server/" + agentSlug(agent.AgentID), "name": agent.Name + " card", "mimeType": "application/json"}}}, nil
	}
	jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, "resources/list", map[string]any{}, requestTraceID(r), requestTraceParent(r))
	return unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
}

func (s *Server) agentResourceRead(r *http.Request, agent Agent, uri string) (any, any) {
	if !agentOwnerConnectionAllowed(r, agent) {
		return nil, connectionOwnerRPCError()
	}
	releaseAuthAdmission(r)
	if agent.AgentID == "hub" {
		result := s.protocolResourceRead(r, uri)
		return result, schemaResourceRPCError(result)
	}
	if !profileAllowsTarget(r, agent.AgentID) {
		return nil, map[string]any{"code": -32003, "message": "access profile denies this resource target"}
	}
	if isContextPluginResourceURI(uri) {
		if _, _, ok := contextPluginResource(uri); !ok {
			return nil, map[string]any{"code": -32602, "message": "unknown Bez Hands context skill"}
		}
		return contextPluginResourceRead(uri), nil
	}
	if isVirtualMCPAgent(agent) {
		return nil, map[string]any{"code": -32601, "message": "resources/read is not supported by this virtual MCP"}
	}
	if isChildMCPAgent(agent) && !strings.HasPrefix(uri, "gptadmin://") {
		return s.childMCPResourceRequest(r, agent, "resources/read", map[string]any{"uri": uri})
	}
	if strings.HasPrefix(agent.AgentID, "shell:") {
		if strings.HasPrefix(uri, nativeReceiptPrefix) {
			return s.nativeReceiptResource(r, agent.AgentID, uri), nil
		}
		if strings.HasPrefix(uri, "gptadmin://task/") {
			return s.taskOutputResourceRead(r, uri, agent.AgentID), nil
		}
		if uri == startupInstructionsResourceURI {
			return s.startupInstructionsResourceRead(r, uri), nil
		}
		b, _ := json.Marshal(s.agentCard(r, agent))
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "application/json", "text": string(b)}}}, nil
	}
	if strings.HasPrefix(uri, "gptadmin://server/") || strings.HasPrefix(uri, "gptadmin://agent/") || !hasCapability(agent, "resources/read") {
		b, _ := json.Marshal(s.agentCard(r, agent))
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "application/json", "text": string(b)}}}, nil
	}
	jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, "resources/read", map[string]any{"uri": uri}, requestTraceID(r), requestTraceParent(r))
	return unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
}

func (s *Server) agentPromptsList(agent Agent, requests ...*http.Request) (any, any) {
	var r *http.Request
	if len(requests) > 0 {
		r = requests[0]
	}
	if agent.AgentID == "hub" || isVirtualMCPAgent(agent) || strings.HasPrefix(agent.AgentID, "shell:") || !hasCapability(agent, "prompts/list") {
		return map[string]any{"prompts": []any{}}, nil
	}
	jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, "prompts/list", map[string]any{}, requestTraceID(r), requestTraceParent(r))
	return unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
}

func (s *Server) agentPromptGet(agent Agent, params map[string]any, requests ...*http.Request) (any, any) {
	var r *http.Request
	if len(requests) > 0 {
		r = requests[0]
	}
	if agent.AgentID == "hub" || isVirtualMCPAgent(agent) || strings.HasPrefix(agent.AgentID, "shell:") || !hasCapability(agent, "prompts/get") {
		return nil, map[string]any{"code": -32601, "message": "prompts/get is not supported by this agent"}
	}
	jobID := s.enqueueRelayWithTraceParentForRequest(r, agent.AgentID, "prompts/get", params, requestTraceID(r), requestTraceParent(r))
	return unwrapMCPUpstream(s.waitRelay(jobID, s.cfg.DefaultTimeout))
}

func hasCapability(agent Agent, cap string) bool {
	for _, item := range agent.Capabilities {
		if item == cap {
			return true
		}
	}
	return false
}

func unwrapMCPUpstream(resp map[string]any) (any, any) {
	status := firstString(resp, "status")
	if status == "failed" {
		return nil, map[string]any{"code": -32000, "message": "upstream MCP call failed", "data": resp}
	}
	if status == "running" || truthy(resp["background"]) {
		return nil, map[string]any{"code": -32001, "message": "upstream MCP call is still running", "data": resp}
	}
	if v, ok := resp["response"]; ok {
		return normalizeMCPUpstreamResult(v), nil
	}
	return normalizeMCPUpstreamResult(resp), nil
}

// Modern MCP clients require resultType on every successful tools/call
// result. Older child servers may return the otherwise valid content and
// structuredContent fields without that extension. Bez Hands owns this relay
// boundary, so complete the envelope here instead of forcing every child
// server to know the Hub's wire contract.
func normalizeMCPUpstreamResult(result any) any {
	m, ok := result.(map[string]any)
	if !ok {
		return result
	}
	if _, exists := m["resultType"]; exists {
		return result
	}
	out := cloneMap(m)
	out["resultType"] = "complete"
	return out
}

func isMCP20260728Request(r *http.Request, body map[string]any) bool {
	if r != nil && strings.TrimSpace(r.Header.Get("MCP-Protocol-Version")) == mcpProtocolVersion {
		return true
	}
	params := mapValue(body["params"])
	meta := mapValue(params["_meta"])
	return firstString(meta, "io.modelcontextprotocol/protocolVersion") == mcpProtocolVersion
}

func withMCPServerResultMeta(result any, serverName, version string) any {
	m, ok := result.(map[string]any)
	if !ok {
		return result
	}
	out := cloneMap(m)
	meta := cloneMap(mapValue(out["_meta"]))
	meta["io.modelcontextprotocol/serverInfo"] = map[string]any{"name": serverName, "version": version}
	out["_meta"] = meta
	return out
}

func mcpRoutingName(method string, params map[string]any) string {
	field := ""
	switch method {
	case "tools/call", "prompts/get":
		field = "name"
	case "resources/read":
		field = "uri"
	case "tasks/get", "tasks/update", "tasks/cancel":
		field = "taskId"
	}
	value, _ := params[field].(string)
	return value
}

func validateMCP20260728RoutingHeaders(r *http.Request, body map[string]any) map[string]any {
	method := firstString(body, "method")
	params := mapValue(body["params"])
	meta := mapValue(params["_meta"])
	bodyVersion := firstString(meta, "io.modelcontextprotocol/protocolVersion")
	headerVersion := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))
	modern := headerVersion == mcpProtocolVersion || bodyVersion == mcpProtocolVersion
	if !modern {
		return nil
	}
	mismatch := func(message string) map[string]any { return map[string]any{"code": -32020, "message": message} }
	if headerVersion != mcpProtocolVersion || (bodyVersion != "" && bodyVersion != headerVersion) {
		return mismatch("MCP-Protocol-Version header is required and must match the request protocol version")
	}
	if got := strings.TrimSpace(r.Header.Get("Mcp-Method")); got != method || got == "" {
		return mismatch("Mcp-Method header must match JSON-RPC method")
	}
	expectedName := mcpRoutingName(method, params)
	if expectedName != "" {
		got := r.Header.Get("Mcp-Name")
		for i := 0; i < len(got); i++ {
			if (got[i] < 0x20 && got[i] != '\t') || got[i] > 0x7e {
				return mismatch("invalid Mcp-Name characters")
			}
		}
		if strings.HasPrefix(got, "=?base64?") && strings.HasSuffix(got, "?=") {
			decoded, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSuffix(strings.TrimPrefix(got, "=?base64?"), "?="))
			if err != nil {
				return mismatch("invalid encoded Mcp-Name")
			}
			got = string(decoded)
		}
		if got != expectedName {
			return mismatch("Mcp-Name header must match the routed request name")
		}
	}
	return nil
}

func (s *Server) mcpEndpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("MCP-Protocol-Version", connectionProtocol(strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))))
	w.Header().Set("Access-Control-Allow-Headers", "authorization, content-type, MCP-Protocol-Version, Mcp-Method, Mcp-Name")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.mcpAuth(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": "Bez Hands MCP", "tools": withReadOnlyExecTool(r, withoutExecuteFacade(r, appsSDKToolsForRequest(r)))})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	var originalBody bytes.Buffer
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(r.Body, &originalBody), r.Body}
	var body map[string]any
	if err := readJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": err.Error()}})
		return
	}
	id := body["id"]
	legacyCodeAlias, aliasErr := canonicalizeLegacyExecuteCode(body)
	if aliasErr != "" {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": aliasErr}})
		return
	}
	if legacyCodeAlias {
		encoded, _ := json.Marshal(body)
		originalBody.Reset()
		originalBody.Write(encoded)
		r.Header = r.Header.Clone()
		if r.Header.Get("Mcp-Name") == "execute" {
			r.Header.Set("Mcp-Name", "exec")
		}
	}
	if headerErr := validateMCP20260728RoutingHeaders(r, body); headerErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": id, "error": headerErr})
		return
	}
	if offlineShellMCP(r) && !s.offlineShellRPCAllowed(r, body) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "this MCP operation requires quorum", "executed": false})
		return
	}
	if firstString(body, "method") == "subscriptions/listen" && isMCP20260728Request(r, body) {
		s.serveTaskSubscription(w, r, body, "")
		return
	}
	method := firstString(body, "method")
	params := mapValue(body["params"])
	r = requestWithCallerChat(requestWithInstructionContext(r, params), params)
	w, r, answered := withProgressStream(w, r, body)
	defer answered()
	var result any
	var rpcErr any
	switch method {
	case "server/discover":
		discovery := mcpDiscoverResult("gptadmin-go-hub", BuildVersion)
		caps := mapValue(discovery["capabilities"])
		caps["tools"] = map[string]any{"listChanged": true}
		caps["resources"] = map[string]any{"listChanged": true, "subscribe": true}
		discovery["instructions"] = agentMap
		result = catalogResultForVersion(discovery, method, isMCP20260728Request(r, body), 30000, "private")
	case "initialize":
		// Legacy compatibility shim; MCP 2026-07-28 itself is stateless.
		protocol := connectionProtocol(firstString(params, "protocolVersion"))
		w.Header().Set("MCP-Protocol-Version", protocol)
		result = map[string]any{"protocolVersion": protocol, "capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "extensions": map[string]any{mcpAppsExtension: map[string]any{}}}, "serverInfo": map[string]any{"name": "gptadmin-go-hub", "version": BuildVersion}, "instructions": agentMap}
	case "notifications/initialized":
		w.WriteHeader(http.StatusNoContent)
		return
	case "tools/list":
		mounts, _ := s.appMountsForRequest(r, true)
		result = catalogResultForVersion(map[string]any{"tools": s.rootMCPTools(r, mounts, fullDetailRequested(params["detail"]))}, method, isMCP20260728Request(r, body), 30000, "private")
	case "tools/call":
		name := firstString(params, "name")
		args := mapValue(params["arguments"])
		if retired := retiredRootTool(name); retired != nil {
			result = mcpToolResult(retired)
			break
		}
		if child, tool, mounted := s.rootToolTarget(r, name); mounted {
			if err := authorizeToolAction(r, child.AgentID, tool, args); err != nil {
				rpcErr = map[string]any{"code": -32003, "message": err.Error()}
				break
			}
			params["name"] = tool
			result, rpcErr, _ = s.agentMCPJSONRPC(r, child, body)
			break
		}
		if _, requested := mapValue(params["_meta"])[nativeOperationSequenceField]; requested {
			rpcErr = map[string]any{"code": -32602, "message": "operationSequence is only supported on the opted-in native shell_exec route", "data": map[string]any{"executed": false}}
			break
		}
		if name == "code_exec" {
			result = mcpToolResult(map[string]any{"status": "failed", "error": "code_exec was renamed to exec; use search then exec"})
			break
		}
		if legacyCodeAlias && name == "execute" {
			name = "exec"
			params["name"] = "exec"
		}
		if name == "execute" || name == "callMcpTool" || name == "call_mcp_tool" {
			// The code-only spelling was rewritten to exec above, so only the
			// direct routing form reaches this point. It is no longer public.
			result = mcpToolResult(retiredExecuteFacadeResult())
			break
		}
		if (name == "execute" || name == "callMcpTool" || name == "call_mcp_tool") && !profileAllowsTarget(r, firstString(args, "target", "server_id", "agent_id")) {
			rpcErr = map[string]any{"code": -32003, "message": "access profile denies this target"}
			break
		}
		if name == "execute" || name == "callMcpTool" || name == "call_mcp_tool" {
			args = cloneMap(args)
			if len(mapValue(args["args"])) > 0 && len(mapValue(args["arguments"])) == 0 {
				args["arguments"] = args["args"]
			}
			if len(mapValue(args["arguments"])) == 0 && firstString(args, "args_json") != "" {
				if parsed, e := toolArgsFromJSON(firstString(args, "args_json")); e == nil {
					args["arguments"] = parsed
				}
			}
		}
		if name == "execute" || name == "callMcpTool" || name == "call_mcp_tool" {
			var err error
			args, err = s.resolveExecutionReference(r, args)
			if err != nil {
				if errors.Is(err, errSchemaReferenceUnavailable) {
					// References are intentionally ephemeral. Expiry/restart is a
					// recoverable tool failure, not a broken Execute protocol.
					result = mcpToolResult(schemaReferenceUnavailableResult())
				} else {
					rpcErr = map[string]any{"code": -32602, "message": err.Error()}
				}
				break
			}
			if firstString(mapValue(params["arguments"]), "ref") != "" {
				params["arguments"] = args
				encoded, _ := json.Marshal(body)
				originalBody.Reset()
				originalBody.Write(encoded)
			}
		}
		if name == "" {
			rpcErr = map[string]any{"code": -32602, "message": "tool name is required"}
		} else if id := virtualMCPToolID(name); id != "" {
			rpcErr = map[string]any{"code": -32601, "message": "tool is exposed only by the optional virtual MCP " + id}
		} else if err := s.authorizePublicFacade(r, name, args); err != nil {
			s.recordActivationTelemetry("failure")
			s.auditToolDecision(r, "hub", name, args, "deny", err.Error(), nil, http.StatusForbidden)
			rpcErr = map[string]any{"code": -32003, "message": err.Error(), "data": map[string]any{"next_step": secretCredentialHint}}
		} else {
			r = requestWithInstructionContext(r, args)
			if failure := s.requireFacadeInstructionContext(r, name, args); failure != nil {
				result = mcpToolResult(failure)
				break
			}
			args = withoutInstructionContext(args)
			if !offlineShellMCP(r) && nodePeerJobTool(name) && s.routeNodePeerJob(w, r, args, originalBody.Bytes()) {
				return
			}
			if (name == "execute" || name == "callMcpTool" || name == "call_mcp_tool") && firstString(args, "tool", "tool_name", "name") == "shell_exec" {
				target := firstString(args, "target", "server_id", "agent_id")
				if strings.HasPrefix(strings.TrimSpace(target), "shell:") && s.forwardNodePeerRequest(w, r, target, originalBody.Bytes(), "/mcp") {
					return
				}
			}
			// Local submissions on /mcp fail with the node peer failure
			// envelope; receipt reads and read-only tools stay available.
			// The direct execute facade is a submission too: a drained node
			// must refuse it with the same envelope, not run it.
			if !nodePeerJobTool(name) && !isReadOnlyTool("hub", name) && s.nodeDrainBlocked() {
				s.writeNodeDrainFailure(w, "/mcp", originalBody.Bytes(), "hub", "")
				return
			}
			if err := s.acceptOperationNumber(r, mapValue(params["_meta"])); err != nil {
				rpcErr = map[string]any{"code": -32602, "message": err.Error(), "data": map[string]any{"executed": false}}
				break
			}
			callArgs, approvalID := approvalArguments(args)
			// In MCP Tasks mode the facade is a transparent router for approval:
			// checkpoint the actual shell target/tool instead of creating a second
			// approval for the execute/callMcpTool wrapper itself. Legacy clients
			// keep the historical wrapper approval behavior below.
			if mcpTasksOptedIn(params) && (name == "execute" || name == "callMcpTool" || name == "call_mcp_tool") {
				nestedTarget := firstString(callArgs, "target", "server_id", "agent_id")
				nestedTool := firstString(callArgs, "tool", "tool_name", "name")
				nestedArgs := mapValue(callArgs["arguments"])
				if len(nestedArgs) == 0 {
					nestedArgs = mapValue(callArgs["args"])
				}
				if len(nestedArgs) == 0 {
					nestedArgs = toolArgsFromTopLevel(callArgs)
				}
				nestedCallArgs, nestedApprovalID := approvalArguments(nestedArgs)
				if nestedApprovalID == "" {
					nestedApprovalID = approvalID
				}
				if strings.HasPrefix(nestedTarget, "shell:") && nestedTool == "shell_exec" {
					if approvalResponse, blocked := s.approvalGate(r, nestedTarget, nestedTool, nestedCallArgs, nestedApprovalID); blocked && firstString(approvalResponse, "status") == "approval_required" {
						result = s.createApprovalShellTask(r, nestedTarget, nestedTool, nestedCallArgs, approvalResponse)
						break
					}
				}
			}
			if result != nil {
				break
			}
			skipHubApproval := mcpTasksOptedIn(params) && (name == "fleetExec" || name == "fleet_exec")
			// The execute facade is a router, not an operation: it has no side
			// effect of its own. Its business call is gated on its own target,
			// tool and action inside executeMCPTool, and its code-only spelling
			// is the code-mode container, whose nested calls are gated
			// individually. The router must not consume a second write budget
			// or ask for a second approval.
			gateTarget, gateTool := "hub", name
			if name == "execute" || name == "callMcpTool" || name == "call_mcp_tool" {
				gateTarget, gateTool = "hub", codeModeTool
			}
			if !skipHubApproval {
				if approvalResponse, blocked := s.approvalGate(r, gateTarget, gateTool, callArgs, approvalID); blocked {
					s.recordActivationTelemetry("failure")
					s.auditToolDecision(r, "hub", name, callArgs, "deny", "approval required", approvalResponse, http.StatusPreconditionRequired)
					rpcErr = map[string]any{"code": -32004, "message": "approval required", "data": approvalResponse}
					break
				}
			}
			if budgetResponse, blocked := s.boundedAutonomousGate(r, gateTarget, gateTool, args); blocked {
				s.recordActivationTelemetry("failure")
				s.auditToolDecision(r, "hub", name, callArgs, "deny", "bounded autonomous budget exhausted", budgetResponse, http.StatusTooManyRequests)
				rpcErr = map[string]any{"code": -32005, "message": "bounded autonomous budget exhausted", "data": budgetResponse}
				break
			}
			s.recordActivationTelemetry("first_tool")
			if mcpTasksOptedIn(params) && (name == "callMcpTool" || name == "call_mcp_tool" || name == "execute") {
				target := firstString(callArgs, "target", "server_id", "agent_id")
				tool := firstString(callArgs, "tool", "tool_name", "name")
				if strings.HasPrefix(target, "shell:") && tool == "shell_exec" {
					callArgs = cloneMap(callArgs)
					callArgs["background"] = true
				}
			}
			var structured any
			if mcpTasksOptedIn(params) && (name == "fleetExec" || name == "fleet_exec") {
				fleetResult, _ := s.fleetExecForRequest(r, callArgs, true)
				structured = fleetResult
			} else {
				structured = s.appsSDKCallForRequest(r, name, callArgs)
			}
			structured = compactExecPresentation(name, callArgs, structured)
			if name == "schema" {
				structured = ensureSchemaToolGuidance(structured, callArgs)
				if payload, ok := structured.(map[string]any); ok && firstString(payload, "status") == "failed" && strings.HasPrefix(firstString(payload, "error"), "unknown tool: ") && payload["hint"] == nil {
					structured = s.appsSDKSchemaForRequest(r, callArgs)
				}
			}
			if taskResult := s.mcpTaskResultFromPayload(structured, params); taskResult != nil {
				result = taskResult
			} else {
				result = mcpToolResult(structured)
				switch name {
				case "ui", "render_gptadmin_dashboard", "renderGptadminDashboard":
				default:
					result = nativeFacadeResult(r, result)
				}
				if name == "schema" {
					result = ensureMCPToolResultSchemaGuidance(result, callArgs)
				}
			}
			s.auditToolDecision(r, "hub", name, callArgs, "allow", "", map[string]any{}, http.StatusOK)
		}
	case "resources/list":
		mounts, _ := s.appMountsForRequest(r, true)
		result = catalogResultForVersion(s.rootMCPResources(r, mounts), method, isMCP20260728Request(r, body), 0, "private")
	case "resources/read":
		uri := firstString(params, "uri")
		if uri == "" {
			rpcErr = map[string]any{"code": -32602, "message": "resource uri is required"}
		} else if child, mounted := s.rootAppResourceTarget(r, uri); mounted {
			result, rpcErr = s.agentResourceRead(r, child, uri)
			if rpcErr == nil {
				if m, ok := result.(map[string]any); ok {
					result = catalogResultForVersion(m, method, isMCP20260728Request(r, body), 0, "private")
				}
			}
		} else {
			payload := s.protocolResourceRead(r, uri)
			if rpcErr = schemaResourceRPCError(payload); rpcErr == nil {
				ttl := 5000
				if isMCPSchemaResourceURI(uri) {
					ttl = 0
				}
				result = catalogResultForVersion(payload, method, isMCP20260728Request(r, body), ttl, "private")
			}
		}
	case "tasks/get":
		if !mcpTasksOptedIn(params) {
			rpcErr = mcpTasksCapabilityError(isMCP20260728Request(r, body))
		} else {
			hint := lookupHint(mapValue(mapValue(params["_meta"])["io.gptadmin/owner"]))
			reply := s.lookupOwner(r, ownerRead{Action: "task", ID: firstString(params, "taskId"), Hint: hint})
			if reply.Failure != nil {
				rpcErr = reply.Failure.rpc()
			} else {
				result = reply.Value
			}
		}
	case "tasks/cancel":
		if !mcpTasksOptedIn(params) {
			rpcErr = mcpTasksCapabilityError(isMCP20260728Request(r, body))
		} else {
			hint := lookupHint(mapValue(mapValue(params["_meta"])["io.gptadmin/owner"]))
			result, rpcErr = s.taskControlAtOwner(r, firstString(params, "taskId"), hint)
		}
	case "tasks/update":
		if !mcpTasksOptedIn(params) {
			rpcErr = mcpTasksCapabilityError(isMCP20260728Request(r, body))
		} else {
			result, rpcErr = s.mcpTaskUpdate(r, firstString(params, "taskId"), mapValue(params["inputResponses"]), "")
		}
	default:
		rpcErr = map[string]any{"code": -32601, "message": "method not found"}
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		if method == "tools/call" && firstString(params, "name") == "schema" {
			result = ensureMCPToolResultSchemaGuidance(result, mapValue(params["arguments"]))
		}
		if isMCP20260728Request(r, body) {
			result = withMCPServerResultMeta(result, "gptadmin-go-hub", BuildVersion)
		}
		resp["result"] = result
	}
	writeJSON(w, http.StatusOK, secretMarkHintForRPC(method, firstString(params, "name"), s.maskOutput(r, resp, false)))
}

func shellJobOutputResources(job *shellJob) []map[string]any {
	if job == nil || job.Result == nil {
		return nil
	}
	result := mapValue(job.Result)
	if len(result) == 0 || !truthy(result["_spilled"]) {
		return nil
	}
	resources := []map[string]any{}
	if path := firstString(result, "stdout_path"); path != "" && !strings.HasPrefix(path, protectedOutputPrefix) {
		resources = append(resources, map[string]any{"uri": "gptadmin://task/" + url.PathEscape(job.ID) + "/stdout", "name": "stdout", "mimeType": "text/plain"})
	}
	if path := firstString(result, "stderr_path"); path != "" && !strings.HasPrefix(path, protectedOutputPrefix) {
		resources = append(resources, map[string]any{"uri": "gptadmin://task/" + url.PathEscape(job.ID) + "/stderr", "name": "stderr", "mimeType": "text/plain"})
	}
	return resources
}

func parseTaskOutputResourceURI(raw string) (taskID, stream string, offset, limit int64, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "gptadmin" || u.Host != "task" {
		return "", "", 0, 0, false
	}
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(parts) != 2 || (parts[1] != "stdout" && parts[1] != "stderr") {
		return "", "", 0, 0, false
	}
	id, err := url.PathUnescape(parts[0])
	if err != nil || id == "" {
		return "", "", 0, 0, false
	}
	const defaultLimit int64 = 1024 * 1024
	offset, limit = 0, defaultLimit
	if rawOffset := strings.TrimSpace(u.Query().Get("offset")); rawOffset != "" {
		parsed, err := strconv.ParseInt(rawOffset, 10, 64)
		if err != nil || parsed < 0 {
			return "", "", 0, 0, false
		}
		offset = parsed
	}
	if rawLimit := strings.TrimSpace(u.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.ParseInt(rawLimit, 10, 64)
		if err != nil || parsed < 1 || parsed > defaultLimit {
			return "", "", 0, 0, false
		}
		limit = parsed
	}
	return id, parts[1], offset, limit, true
}

func taskOutputResourceURI(taskID, stream string, offset, limit int64) string {
	base := "gptadmin://task/" + url.PathEscape(taskID) + "/" + stream
	if offset <= 0 && (limit <= 0 || limit == 1024*1024) {
		return base
	}
	q := url.Values{}
	if offset > 0 {
		q.Set("offset", strconv.FormatInt(offset, 10))
	}
	if limit > 0 && limit != 1024*1024 {
		q.Set("limit", strconv.FormatInt(limit, 10))
	}
	if encoded := q.Encode(); encoded != "" {
		return base + "?" + encoded
	}
	return base
}

func (s *Server) taskOutputResourceRead(r *http.Request, uri, owner string) map[string]any {
	taskID, stream, offset, limit, ok := parseTaskOutputResourceURI(uri)
	if !ok {
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "invalid Bez Hands task resource"}}}
	}
	s.mu.Lock()
	job := s.shellJobs[taskID]
	if job == nil || (owner != "" && owner != "shell:"+job.Server && owner != "hub") {
		s.mu.Unlock()
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "task resource not found"}}}
	}
	caller, acl := job.Caller, job.FilesystemACL
	result := mapValue(job.Result)
	path := firstString(result, stream+"_path")
	server := job.Server
	s.mu.Unlock()
	if err := s.authorizeTaskReceipt(r, caller, acl); err != nil {
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "task resource not found"}}}
	}
	if path == "" || strings.HasPrefix(path, protectedOutputPrefix) {
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "task output was not spilled"}}}
	}
	readArgs := map[string]any{"action": "read_file", "path": path, "max_bytes": limit, "offset": offset}
	filesystemACL, err := filesystemACLForRequest(r, "shell:"+server, "system_inspect", readArgs)
	if err != nil {
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "task resource not found"}}}
	}
	read := s.callShellToolWithFilesystemACLForRequest(r, "shell:"+server, "system_inspect", readArgs, false, s.cfg.DefaultTimeout, requestTraceID(r), requestTraceParent(r), nil, filesystemACL)
	if firstString(read, "status") == "failed" || truthy(read["background"]) {
		b, _ := json.Marshal(read)
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "application/json", "text": string(b)}}}
	}
	response := mapValue(read["response"])
	structured := mapValue(response["structuredContent"])
	// Shell jobs wrap the actual ShellMCP tool result under structuredContent.result.
	// Unwrap that layer before reading system_inspect's own structuredContent.
	if inner := mapValue(structured["result"]); len(inner) > 0 {
		if innerStructured := mapValue(inner["structuredContent"]); len(innerStructured) > 0 {
			structured = innerStructured
		}
	}
	inspection := mapValue(structured["inspection"])
	// The chunk is returned byte for byte: a trim would drop the trailing
	// newline of every chunk and merge the lines across a chunk boundary, so
	// the recovered source would not be the source that was written.
	content, _ := inspection["content"].(string)
	bytesRead := int64(intFromAny(inspection["bytes_read"]))
	totalSize := int64(intFromAny(inspection["size"]))
	actualOffset := int64(intFromAny(inspection["offset"]))
	out := map[string]any{
		"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": content}},
		"offset":   actualOffset, "bytesRead": bytesRead, "totalSize": totalSize,
	}
	if truthy(inspection["truncated"]) || (totalSize > 0 && actualOffset+bytesRead < totalSize) {
		out["nextUri"] = taskOutputResourceURI(taskID, stream, actualOffset+bytesRead, limit)
	}
	return out
}

func mcpDiscoverResult(name, version string) map[string]any {
	return map[string]any{
		"resultType":        "complete",
		"supportedVersions": []string{mcpProtocolVersion},
		"capabilities": map[string]any{
			"tools":     map[string]any{},
			"resources": map[string]any{},
			"prompts":   map[string]any{},
			"extensions": map[string]any{
				"io.modelcontextprotocol/tasks": map[string]any{},
				// ui:// views of the Hub and of child MCPs are served unchanged.
				mcpAppsExtension: map[string]any{},
			},
		},
		"serverInfo": map[string]any{"name": name, "version": version},
		"ttlMs":      30000,
		"cacheScope": "public",
	}
}

func approvalTaskInputRequests(approvalID string) map[string]any {
	message := "Administrator approval is required before execution."
	if approvalID != "" {
		message += " Approval handle: " + approvalID
	}
	return map[string]any{
		"approval": map[string]any{
			"method": "elicitation/create",
			"params": map[string]any{
				"mode":    "form",
				"message": message,
				"requestedSchema": map[string]any{
					"type":                 "object",
					"properties":           map[string]any{"approved": map[string]any{"type": "boolean"}},
					"required":             []string{"approved"},
					"additionalProperties": false,
				},
			},
		},
	}
}

func (s *Server) createApprovalShellTask(r *http.Request, target, toolName string, args map[string]any, approvalResponse map[string]any) map[string]any {
	server := canonicalShellQueueName(strings.TrimPrefix(target, "shell:"))
	id, createdAt := s.newOwnerTaskID(s.localReadbackOwnerID())
	job := &shellJob{
		ID:            id,
		Server:        server,
		Caller:        taskCallerFromRequest(r),
		TraceID:       requestTraceID(r),
		TraceParent:   requestTraceParent(r),
		ToolName:      toolName,
		Arguments:     cloneMap(args),
		CreatedAt:     createdAt,
		Status:        "input_required",
		ApprovalID:    firstString(approvalResponse, "approval_id"),
		ApprovalActor: s.actorForRequest(r),
	}
	if profile, ok := AccessProfileFromRequest(r); ok {
		job.ApprovalProfileID = profile.ID
	}
	if toolName == "shell_exec" {
		job.Cmd = firstString(args, "cmd", "command")
		job.Cwd = firstString(args, "cwd")
		job.Timeout = intFromAny(args["timeout"])
		job.Env = mapValue(args["env"])
	}
	s.mu.Lock()
	owner, err := s.ensureTaskOwnerLocked()
	if err != nil {
		s.mu.Unlock()
		return taskPersistenceFailure(err)
	}
	job.OwnerID = owner
	change := s.beginTaskMutationLocked(job.ID)
	s.shellJobs[job.ID] = job
	if err := change.commit(); err != nil {
		s.mu.Unlock()
		return taskPersistenceFailure(err)
	}
	s.mu.Unlock()
	out := mcpCreateTaskResult(job.ID, job.CreatedAt, job.CreatedAt, job.Status)
	out["statusMessage"] = "Administrator approval is required before execution"
	out["inputRequests"] = approvalTaskInputRequests(job.ApprovalID)
	return out
}

func (s *Server) mcpTaskResultFromPayload(payload any, params map[string]any) map[string]any {
	if !mcpTasksOptedIn(params) {
		return nil
	}
	m, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	jobID := firstString(m, "task_id", "job_id")
	if jobID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.shellJobs[jobID]; j != nil {
		updated := j.StartedAt
		if updated <= 0 {
			updated = j.CreatedAt
		}
		return mcpCreateTaskResult(j.ID, j.CreatedAt, updated, j.Status)
	}
	if j := s.relayJobs[jobID]; j != nil {
		updated := j.StartedAt
		if updated <= 0 {
			updated = j.CreatedAt
		}
		out := mcpCreateTaskResult(j.ID, j.CreatedAt, updated, j.Status)
		if j.Method == "task/group" && j.Status == "input_required" {
			if inputRequests := s.taskGroupInputRequestsLocked(j); len(inputRequests) > 0 {
				out["inputRequests"] = inputRequests
			}
		}
		return out
	}
	return nil
}

func (s *Server) taskGroupInputRequestsLocked(group *relayJob) map[string]any {
	if group == nil || group.Method != "task/group" {
		return nil
	}
	handles := []string{}
	targets := []string{}
	for _, id := range taskGroupChildIDs(group) {
		if job := s.shellJobs[id]; job != nil && job.Status == "input_required" && job.ApprovalID != "" {
			handles = append(handles, job.ApprovalID)
			targets = append(targets, "shell:"+job.Server)
		}
	}
	if len(handles) == 0 {
		return nil
	}
	message := fmt.Sprintf("Administrator approval is required for %d fleet targets: %s. Approval handles: %s", len(handles), strings.Join(targets, ", "), strings.Join(handles, ", "))
	return map[string]any{
		"approval": map[string]any{
			"method": "elicitation/create",
			"params": map[string]any{
				"mode": "form", "message": message,
				"requestedSchema": map[string]any{
					"type": "object", "properties": map[string]any{"approved": map[string]any{"type": "boolean"}},
					"required": []string{"approved"}, "additionalProperties": false,
				},
			},
		},
	}
}

func approvalInputDecision(inputResponses map[string]any) (string, error) {
	approvalResponse := mapValue(inputResponses["approval"])
	if len(approvalResponse) == 0 {
		return "", fmt.Errorf("approval input response is required")
	}
	action := firstString(approvalResponse, "action")
	if action == "decline" || action == "cancel" {
		return "decline", nil
	}
	if action != "accept" {
		return "", fmt.Errorf("approval input response action must be accept or decline")
	}
	if !truthy(mapValue(approvalResponse["content"])["approved"]) {
		return "", fmt.Errorf("approval response must contain content.approved=true")
	}
	return "accept", nil
}

func (s *Server) shellApprovalReadyLocked(job *shellJob) error {
	if job == nil || job.Status != "input_required" || job.ApprovalID == "" {
		return nil
	}
	approval := s.approvals[job.ApprovalID]
	if approval == nil {
		return fmt.Errorf("approval %s is missing", job.ApprovalID)
	}
	now := s.now()
	if approval.Status != "approved" || !now.Before(approval.ExpiresAt) {
		return fmt.Errorf("approval %s is not approved or has expired", job.ApprovalID)
	}
	digestBytes, err := json.Marshal(job.Arguments)
	if err != nil {
		return fmt.Errorf("task arguments cannot be serialized")
	}
	if approval.Target != "shell:"+job.Server || approval.Tool != job.ToolName || approval.ArgumentsDigest != sha256Hex(digestBytes) || approval.ProfileID != job.ApprovalProfileID || approval.Actor != job.ApprovalActor {
		return fmt.Errorf("approval %s does not match child task %s", job.ApprovalID, job.ID)
	}
	return nil
}

func (s *Server) detailedTaskGroup(group *relayJob) map[string]any {
	s.refreshTaskGroupLocked(group)
	out := s.detailedRelayTaskBase(group)
	ids := taskGroupChildIDs(group)
	children := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		entry := map[string]any{"taskId": id, "status": s.taskStatusLocked(id)}
		if j := s.shellJobs[id]; j != nil {
			entry["target"] = "shell:" + j.Server
			entry["tool"] = j.ToolName
		}
		if j := s.relayJobs[id]; j != nil && j.Method != "task/group" {
			entry["target"] = j.AgentID
			entry["method"] = j.Method
		}
		children = append(children, entry)
	}
	out["children"] = children
	if group.Status == "input_required" {
		if inputRequests := s.taskGroupInputRequestsLocked(group); len(inputRequests) > 0 {
			out["inputRequests"] = inputRequests
		}
	}
	progress := mapValue(mapValue(out["_meta"])["io.gptadmin/taskProgress"])
	if group.Result != nil {
		progress["counts"] = group.Result["counts"]
	}
	progress["childCount"] = len(children)
	meta := cloneMap(mapValue(out["_meta"]))
	meta["io.gptadmin/taskProgress"] = progress
	out["_meta"] = meta
	return out
}

// Task receipts are reconstructed on read and must survive a writer handoff unchanged.
func taskReceiptBrand(branded bool) string {
	if branded {
		return "Bez Hands"
	}
	return "GPTAdmin"
}

func (s *Server) detailedRelayTaskBase(j *relayJob) map[string]any {
	updated := j.DoneAt
	if updated <= 0 {
		updated = j.StartedAt
	}
	if updated <= 0 {
		updated = j.CreatedAt
	}
	out := mcpCreateTaskResult(j.ID, j.CreatedAt, updated, j.Status)
	out["resultType"] = "complete"
	if j.ParentTaskID != "" {
		out["parentTaskId"] = j.ParentTaskID
	}
	out["statusMessage"] = taskReceiptBrand(s.cfg.BrandedInstructions) + " relay operation " + mcpTaskStatus(j.Status)
	out["launcher"] = launcherSummary(j.Caller)
	if j.ParentTaskID != "" {
		out["parentTaskId"] = j.ParentTaskID
	}
	progress := map[string]any{"stage": mcpTaskStatus(j.Status), "target": j.AgentID, "method": j.Method}
	now := nowFloat()
	if j.StartedAt > 0 {
		progress["elapsedMs"] = int64((now - j.StartedAt) * 1000)
	}
	if j.DoneAt > 0 && j.StartedAt > 0 {
		progress["durationMs"] = int64((j.DoneAt - j.StartedAt) * 1000)
		delete(progress, "elapsedMs")
	}
	meta := cloneMap(mapValue(out["_meta"]))
	meta["io.gptadmin/taskProgress"] = progress
	out["_meta"] = meta
	return out
}

func (s *Server) mcpTaskGet(taskID, owner string) (any, any) {
	return s.mcpTaskGetForRequest(nil, taskID, owner)
}

func (s *Server) mcpTaskGetForRequest(r *http.Request, taskID, owner string) (any, any) {
	if taskID == "" {
		return nil, map[string]any{"code": -32602, "message": "taskId is required"}
	}
	s.mu.Lock()
	if err := s.refreshTaskRecordsLocked(taskID); err != nil {
		s.mu.Unlock()
		return nil, taskPersistenceRPCError(err)
	}
	if j := s.shellJobs[taskID]; j != nil {
		if offlineShellMCP(r) && !s.offlineShellJobAllowedLocked(r, j) {
			s.mu.Unlock()
			return nil, map[string]any{"code": -32602, "message": "unknown taskId"}
		}
		if j.ReceiptTarget != "" && !profileAllowsTarget(r, j.ReceiptTarget) {
			s.mu.Unlock()
			return nil, map[string]any{"code": -32602, "message": "unknown taskId"}
		}
		if !shellTaskOwnedBy(j, owner) {
			s.mu.Unlock()
			return nil, map[string]any{"code": -32602, "message": "invalid taskId for this MCP server"}
		}
		if needsClientReceipt(r, j) {
			s.mu.Unlock()
			if stored, complete := s.clientHistoryTask(r, taskID, owner); stored != nil {
				return s.detailedShellTask(stored), nil
			} else if complete {
				return nil, map[string]any{"code": -32602, "message": "unknown taskId"}
			}
			return nil, readOffline.rpc()
		}
		result, caller, acl := s.detailedShellTask(j), j.Caller, j.FilesystemACL
		s.mu.Unlock()
		if err := s.authorizeTaskReceipt(r, caller, acl); err != nil {
			return nil, map[string]any{"code": -32602, "message": "unknown taskId"}
		}
		return result, nil
	}
	if j := s.relayJobs[taskID]; j != nil && !offlineShellMCP(r) {
		if j.Method == "task/group" {
			if owner != "" && owner != "hub" {
				s.mu.Unlock()
				return nil, map[string]any{"code": -32602, "message": "invalid taskId for this MCP server"}
			}
			result, caller := s.detailedTaskGroup(j), j.Caller
			s.mu.Unlock()
			if err := s.authorizeTaskReceipt(r, caller, nil); err != nil {
				return nil, map[string]any{"code": -32602, "message": "unknown taskId"}
			}
			return result, nil
		}
		if owner != "" && owner != j.AgentID && owner != "hub" {
			s.mu.Unlock()
			return nil, map[string]any{"code": -32602, "message": "invalid taskId for this MCP server"}
		}
		result, caller := s.detailedRelayTask(j), j.Caller
		s.mu.Unlock()
		if err := s.authorizeTaskReceipt(r, caller, nil); err != nil {
			return nil, map[string]any{"code": -32602, "message": "unknown taskId"}
		}
		return result, nil
	}
	s.mu.Unlock()
	if j, complete := s.clientHistoryTask(r, taskID, owner); j != nil {
		return s.detailedShellTask(j), nil
	} else if !complete {
		return nil, readOffline.rpc()
	}
	return nil, map[string]any{"code": -32602, "message": "unknown taskId"}
}

func (s *Server) detailedShellTask(j *shellJob) map[string]any {
	updated := j.DoneAt
	if updated <= 0 {
		updated = j.StartedAt
	}
	if updated <= 0 {
		updated = j.CreatedAt
	}
	out := mcpCreateTaskResult(j.ID, j.CreatedAt, updated, j.Status)
	out["resultType"] = "complete"
	out["statusMessage"] = taskReceiptBrand(s.cfg.BrandedInstructions) + " shell operation " + mcpTaskStatus(j.Status)
	if text := s.partials.text(j.ID); text != "" && j.Status == "running" {
		out["statusMessage"] = text
	}
	out["launcher"] = launcherSummary(j.Caller)
	out["executor_node"] = j.Server
	if j.Status == "input_required" {
		out["inputRequests"] = approvalTaskInputRequests(j.ApprovalID)
	} else if j.Status == "completed" {
		out["result"] = mcpToolResult(shellJobResponse(j))
	} else if j.Status == "failed" {
		out["error"] = map[string]any{"code": -32000, "message": "Bez Hands shell task failed", "data": redactSecretValues(j.Error, j.SecretValues)}
	}
	progress := map[string]any{"stage": mcpTaskStatus(j.Status), "target": "shell:" + j.Server, "tool": j.ToolName}
	now := nowFloat()
	if j.StartedAt > 0 {
		progress["elapsedMs"] = int64((now - j.StartedAt) * 1000)
	}
	if j.DoneAt > 0 && j.StartedAt > 0 {
		progress["durationMs"] = int64((j.DoneAt - j.StartedAt) * 1000)
		delete(progress, "elapsedMs")
	}
	if result := mapValue(j.Result); len(result) > 0 {
		if n, ok := int64FromAny(result["stdout_bytes"]); ok && n > 0 {
			progress["stdoutBytes"] = n
		}
		if n, ok := int64FromAny(result["stderr_bytes"]); ok && n > 0 {
			progress["stderrBytes"] = n
		}
		if _, ok := result["returncode"]; ok {
			progress["returnCode"] = intFromAny(result["returncode"])
		}
		if truthy(result["timed_out"]) {
			progress["timedOut"] = true
		}
		if truthy(result["_spilled"]) {
			progress["spilled"] = true
		}
	}
	if j.Status == "queued" {
		for i, id := range s.shellQueues[j.Server] {
			if id == j.ID {
				progress["queuePosition"] = i + 1
				break
			}
		}
	}
	meta := cloneMap(mapValue(out["_meta"]))
	meta["io.gptadmin/taskProgress"] = progress
	out["_meta"] = meta
	return out
}

func (s *Server) detailedRelayTask(j *relayJob) map[string]any {
	if j.Method == "task/group" {
		return s.detailedTaskGroup(j)
	}
	out := s.detailedRelayTaskBase(j)
	if j.Status == "completed" {
		if v, ok := relayJobResponse(j)["response"]; ok {
			out["result"] = v
		}
	} else if j.Status == "failed" {
		out["error"] = map[string]any{"code": -32000, "message": "Bez Hands relay task failed", "data": j.Error}
	}
	return out
}

func (s *Server) bridgeKeyMatches(key string) bool {
	if s.cfg.BridgeKey == "" || key != s.cfg.BridgeKey {
		return false
	}
	// The default bridge key is the legacy CTL bearer. A separately configured
	// bridge credential remains valid after the migration deadline.
	return s.cfg.BridgeKey != s.cfg.CtlToken || s.legacyCtlTokenAllowed()
}

func (s *Server) mcpPrompt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.bridgeKeyMatches(r.URL.Query().Get("key")) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	target := r.URL.Query().Get("target")
	if target == "" || target == "all" {
		s.mu.Lock()
		servers := s.publicServersLocked(nil)
		s.mu.Unlock()
		var b strings.Builder
		b.WriteString("You have Bez Hands MCP tools. Use JSON target/tool/args.\nAvailable servers:\n")
		for _, srv := range servers {
			b.WriteString("  " + fmt.Sprint(srv["server_id"]) + " (" + fmt.Sprint(srv["kind"]) + ")\n")
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(b.String()))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("Tools for " + target + " are available through /mcp-relay/list_mcp_tools or /mcp JSON-RPC tools/list.\n"))
}

func (s *Server) mcpPromptCall(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.bridgeKeyMatches(r.URL.Query().Get("key")) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	var req map[string]any
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	tool := firstString(req, "tool", "tool_name", "name")
	args := mapValue(req["args"])
	if len(args) == 0 {
		args = mapValue(req["arguments"])
	}
	if tool == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "tool is required"})
		return
	}
	// The legacy bridge key is an ingress credential, not a scoped MCP client.
	// Treat bridge calls as read-only until the caller migrates to an OAuth
	// connection with an explicit access profile; otherwise this endpoint would
	// invoke the executor with a nil request and bypass policy gates.
	bridgeRequest := requestWithAuthClaims(r, map[string]any{
		"sub":         "legacy-bridge",
		"scope":       "gptadmin.read",
		"access_mode": accessModeReadonly,
	})
	if err := s.authorizePublicFacade(bridgeRequest, tool, args); err != nil {
		s.auditToolDecision(bridgeRequest, "bridge", tool, args, "deny", err.Error(), nil, http.StatusForbidden)
		writeJSON(w, http.StatusForbidden, map[string]any{"status": "failed", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "completed", "result": s.appsSDKCallForRequest(bridgeRequest, tool, args)})
}

// canonicalizeLegacyExecuteCode accepts only the narrow stale-schema ChatGPT
// transport shape. It rewrites the public name before routing, policy,
// instruction, approval, audit, or execution handling. Direct tool arguments
// are never accepted through this compatibility path.
func canonicalizeLegacyExecuteCode(body map[string]any) (bool, string) {
	params := mapValue(body["params"])
	if firstString(body, "method") != "tools/call" || firstString(params, "name") != "execute" {
		return false, ""
	}
	args := mapValue(params["arguments"])
	code := firstString(args, "code")
	allowed := map[string]bool{"code": true, "context": true, "timeout_ms": true, "max_calls": true, "heap_bytes": true, "max_output_bytes": true}
	if code == "" {
		return false, ""
	}
	for key := range args {
		if !allowed[key] {
			return false, "legacy code alias cannot mix code with direct execution arguments"
		}
	}
	params["name"] = "exec"
	body["params"] = params
	return true, ""
}

func (s *Server) appsSDKCall(name string, args map[string]any) any {
	switch name {
	case "secret_request", "secret_status":
		return s.secretToolForRequest(nil, name, args)
	case "ui", "render_gptadmin_dashboard", "renderGptadminDashboard":
		s.mu.Lock()
		servers := s.publicServersLocked(nil)
		s.mu.Unlock()
		return map[string]any{
			"status":       "ready",
			"app":          "Bez Hands MCP",
			"server_count": len(servers),
			"servers":      servers,
			"hint":         "Interactive dashboard rendered. Search tools, then use exec for calls; discover/schema remain read-only compatibility tools.",
		}
	case "resource_receipt":
		return s.appsSDKResourceReceipt(nil, firstString(args, "uri"))
	case "discover", "list_mcp_servers", "listMcpServers":
		s.mu.Lock()
		servers := s.publicServersLockedWithDetail(nil, fullDetailRequested(args["detail"]))
		mesh := s.meshSummaryLocked()
		s.mu.Unlock()
		return map[string]any{"servers": servers, "mesh": mesh}
	case "pending", "list_pending_servers", "approve_pending_server":
		result, _ := s.callHubToolForRequest(nil, name, args)
		return result
	case "demo":
		result, _ := s.callHubTool(name, args)
		return result
	case fleetTransferToolName:
		result, _ := s.callHubTool(name, args)
		return result
	case "list_mcp_agents", "listMcpAgents":
		s.mu.Lock()
		agents := s.publicAgentsLocked(nil)
		s.mu.Unlock()
		return map[string]any{"agents": agents}
	case "schema", "list_mcp_tools", "listMcpTools":
		return s.appsSDKSchemaForRequest(nil, args)
	case "inspect", "inspect_system", "inspectSystem":
		target := firstString(args, "target", "server_id", "agent_id")
		selectedTarget, status, detail := s.selectMCPRelayTarget(target)
		if status != http.StatusOK {
			return map[string]any{"server_id": target, "status": "failed", "error": map[string]any{"status_code": status, "message": detail}}
		}
		if strings.HasPrefix(selectedTarget, "file:") {
			backing := "shell:" + strings.TrimPrefix(selectedTarget, "file:")
			resp := s.callShellTool(backing, "system_inspect", toolArgsFromTopLevel(args), false, s.cfg.DefaultTimeout)
			resp["server_id"] = selectedTarget
			return resp
		}
		if !strings.HasPrefix(selectedTarget, "shell:") {
			return map[string]any{"server_id": selectedTarget, "status": "failed", "error": "system inspection requires a file:* target (shell:* remains accepted for legacy agents)"}
		}
		return s.callShellTool(selectedTarget, "system_inspect", toolArgsFromTopLevel(args), false, s.cfg.DefaultTimeout)
	case "execute", "call_mcp_tool", "callMcpTool":
		// The direct execute facade is a router, not a privileged path: it
		// resolves the target and the tool and then runs the ordinary
		// authorized dispatch (executeMCPTool).
		return s.appsSDKCallMCP(nil, name, args)
	case "job", "get_mcp_job", "getMcpJob":
		if err := validateToolOutputDetail(args["detail"]); err != nil {
			return map[string]any{"status": "failed", "error": err.Error()}
		}
		result, _ := s.taskReceiptForRequest(nil, firstString(args, "id", "job_id"), args["detail"])
		return result
	default:
		return map[string]any{"error": "unknown tool", "tool": name}
	}
}

func (s *Server) appsSDKCallRawForRequest(r *http.Request, name string, args map[string]any) any {
	if err := s.normalizePublicTargetArgs(args); err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}
	}
	if name == "code_exec" {
		return map[string]any{"status": "failed", "error": "code_exec was renamed to exec; use search then exec"}
	}
	if name == "execute" || name == "call_mcp_tool" || name == "callMcpTool" {
		return s.appsSDKCallMCP(r, name, args)
	}
	if name == "expand" {
		return s.expandOperation(r, args)
	}
	if name == "search" {
		return s.searchToolsForRequest(r, args)
	}
	if name == "exec" {
		response, status := s.callCodeModeTool(r, args)
		if status >= http.StatusBadRequest {
			return response
		}
		return response
	}
	if name == "discover" || name == "list_mcp_servers" || name == "listMcpServers" {
		exposeAllowed := name == "discover" && s.exposeOffered(r) && exposeDiscoveryQuery(firstString(args, "query")) && s.requestHasAdminRole(r) && profileAllowsTool(r, exposeToolName)
		s.mu.Lock()
		defer s.mu.Unlock()
		result := map[string]any{"servers": s.publicServersLockedWithDetail(r, true)}
		// Compact and filtered responses discard topology. Don't wait on heartbeat I/O under the Hub lock.
		full := args["detail"] == "full" || ((args["detail"] == nil || args["detail"] == "") && s.hubSettingBoolLocked("tool_output_verbose"))
		if full && firstString(args, "query", "status") == "" {
			result["mesh"] = s.meshSummaryLocked()
		}
		if name == "discover" && fileShareDiscoveryQuery(firstString(args, "query")) && profileAllowsTool(r, fileShareToolName) {
			result["files"] = map[string]any{"tool": fileShareToolName, "schema": "schema({target:'hub',tool:'file_share'})", "catalog": "control:hub control_catalog({section:'deployment'}) → intents.files"}
		}
		if exposeAllowed {
			result["expose"] = map[string]any{"tool": exposeToolName, "schema": "schema({target:'hub',tool:'expose_service'})", "catalog": "control:hub control_catalog({section:'deployment'}) -> intents.expose"}
		}
		return result
	}
	if id := virtualMCPToolID(name); id != "" {
		return map[string]any{"status": "failed", "error": "tool is exposed only by the optional virtual MCP " + id}
	}
	if isSecretHubTool(name) {
		return s.secretToolForRequest(r, name, args)
	}
	if name == "resource_receipt" {
		return s.appsSDKResourceReceipt(r, firstString(args, "uri"))
	}
	if nodePeerJobTool(name) && args["verify_outcome"] == true {
		return s.verifyNativeEffectOutcome(r, args)
	}
	if nodePeerJobTool(name) && !legacyJobTarget(args) {
		reply := s.lookupJob(r, args)
		if reply.Failure != nil {
			return map[string]any{"status": "failed", "error": reply.Failure, "retryable": reply.Failure.Retryable}
		}
		return reply.Value
	}
	if nodePeerJobTool(name) {
		if response, found := s.childSchemaJobForRequest(r, firstString(args, "id", "job_id")); found {
			return s.withSchemaContractMetadata(response)
		}
	}
	if name == "demo" || name == "pending" || name == "list_pending_servers" || name == "approve_pending_server" {
		result, _ := s.callHubToolForRequest(r, name, args)
		return result
	}
	if name == fleetTransferToolName || name == fileShareToolName || name == exposeToolName || name == publishPortTool {
		result, _ := s.callHubToolForRequest(r, name, args)
		return result
	}
	if name == "schema" || name == "list_mcp_tools" || name == "listMcpTools" {
		if err := s.authorizePublicFacade(r, name, args); err != nil {
			return map[string]any{"server_id": firstString(args, "target", "server_id", "agent_id"), "status": "failed", "error": err.Error()}
		}
		requestedTarget := firstString(args, "target", "server_id", "agent_id")
		if requestAccessMode(r) == accessModeReadonly && requestedTarget != "hub" && !strings.HasPrefix(requestedTarget, "shell:") && !strings.HasPrefix(requestedTarget, "file:") && !strings.HasPrefix(requestedTarget, "control:") {
			return map[string]any{"server_id": requestedTarget, "status": "completed", "response": map[string]any{"tools": []map[string]any{}}}
		}
		return s.appsSDKSchemaForRequest(r, args)
	}
	if name == "inspect" || name == "inspect_system" || name == "inspectSystem" {
		if err := s.authorizePublicFacade(r, name, args); err != nil {
			return map[string]any{"server_id": firstString(args, "target", "server_id", "agent_id"), "status": "failed", "error": err.Error()}
		}
		target := firstString(args, "target", "server_id", "agent_id")
		selectedTarget, status, detail := s.selectMCPRelayTarget(target)
		if status != http.StatusOK {
			return map[string]any{"server_id": target, "status": "failed", "error": map[string]any{"status_code": status, "message": detail}}
		}
		if !strings.HasPrefix(selectedTarget, "shell:") && !strings.HasPrefix(selectedTarget, "file:") {
			return map[string]any{"server_id": selectedTarget, "status": "failed", "error": "system inspection requires a file:* target (shell:* remains accepted for legacy agents)"}
		}
		response, responseStatus := s.executeMCPTool(r, selectedTarget, "system_inspect", toolArgsFromTopLevel(args), false, s.cfg.DefaultTimeout, "")
		if responseStatus >= http.StatusBadRequest {
			return map[string]any{"server_id": selectedTarget, "status": "failed", "error": response}
		}
		return response
	}
	if requestAccessMode(r) == accessModeReadonly && (name == "schema" || name == "list_mcp_tools" || name == "listMcpTools") {
		target := firstString(args, "target", "server_id", "agent_id")
		if target != "hub" && !strings.HasPrefix(target, "shell:") && !strings.HasPrefix(target, "file:") {
			return map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": []map[string]any{}}}
		}
	}
	if name == "fleetExec" || name == "fleet_exec" {
		response, _ := s.fleetExecForRequest(r, args, false)
		return response
	}
	if name == "job" || name == "get_mcp_job" || name == "getMcpJob" {
		if err := validateToolOutputDetail(args["detail"]); err != nil {
			return map[string]any{"status": "failed", "error": err.Error()}
		}
		result, _ := s.taskReceiptForRequest(r, firstString(args, "id", "job_id"), args["detail"])
		return result
	}
	result := s.appsSDKCall(name, args)
	if requestAccessMode(r) != accessModeReadonly || (name != "schema" && name != "list_mcp_tools" && name != "listMcpTools") {
		return result
	}
	payload, ok := result.(map[string]any)
	if !ok {
		return result
	}
	target := firstString(args, "target", "server_id", "agent_id")
	response := mapValue(payload["response"])
	if raw, ok := response["tools"].([]map[string]any); ok {
		response["tools"] = toolsForRequest(r, target, raw)
	}
	return payload
}

func (s *Server) appsSDKSchemaForRequest(r *http.Request, args map[string]any) any {
	releaseAuthAdmission(r)
	target := firstString(args, "target", "server_id", "agent_id")
	selectedTarget, status, detail := s.selectMCPRelayTarget(target)
	if status != http.StatusOK {
		return map[string]any{"server_id": target, "status": "failed", "error": map[string]any{"status_code": status, "message": detail}}
	}
	target = selectedTarget
	var result map[string]any
	if target == "hub" {
		result = map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": s.hubToolsForRequest(r)}}
	} else if virtual, ok := virtualMCPDefinitions[target]; ok {
		result = map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": s.virtualMCPToolsForRequest(r, virtual)}}
	} else if strings.HasPrefix(target, "shell:") {
		result = map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": shellTools()}}
	} else if strings.HasPrefix(target, "file:") {
		result = map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": s.fileToolsForTarget(target)}}
	} else if strings.HasPrefix(target, "control:") {
		// Keep the caller and public surface for the common filtering below;
		// schema discovery must not enqueue work for a non-polling target.
		result = map[string]any{"server_id": target, "status": "completed", "response": map[string]any{"tools": controlTools(target)}}
	} else {
		s.mu.Lock()
		child, exists := s.exposedAgentByIDLocked(target)
		s.mu.Unlock()
		r = s.personalChildRequest(r, child)
		if exists && !agentOwnerConnectionAllowed(r, child) {
			return map[string]any{"server_id": target, "status": "failed", "error": "connection does not own this target"}
		}
		if exists && isChildMCPAgent(child) {
			// Explicit tools/list is discovery, not executable work. Fail
			// promptly if the owner is unavailable; never allocate a Job.
			started := time.Now()
			result = s.directChildSchemaForRequest(r, child)
			if firstString(result, "status") == "completed" {
				s.repairFailedChildSearch(r, child, started, mapValue(result["response"]))
			}
		} else {
			waitBudget := s.cfg.DefaultTimeout
			if r != nil {
				if err := r.Context().Err(); err != nil {
					return map[string]any{"server_id": target, "status": "failed", "error": err.Error()}
				}
				if deadline, ok := r.Context().Deadline(); ok {
					waitBudget = minDuration(waitBudget, time.Until(deadline))
				}
			}
			jobID := s.enqueueRelayWithTraceParentForRequest(r, target, "tools/list", map[string]any{}, requestTraceID(r), requestTraceParent(r))
			result = s.waitRelay(jobID, waitBudget)
		}
	}
	if response, ok := result["response"].(map[string]any); ok {
		if response["tools"] != nil {
			r = s.schemaResourceRequest(r)
			if err := requestAccessStateFailure(r); err != nil {
				return map[string]any{"server_id": target, "status": "failed", "error": err.Error()}
			}
			// Relay JSON decodes to []any; apply the same policy as local definitions.
			tools, local := response["tools"].([]map[string]any)
			if !local {
				if !validChildToolsArray(response["tools"]) {
					return map[string]any{"server_id": target, "status": "failed", "error": "invalid MCP tools list"}
				}
				tools = searchChildToolMaps(response["tools"])
			}
			response["tools"] = toolsForRequest(r, target, tools)
		}
	}
	if tool := firstString(args, "tool"); tool != "" {
		if response, ok := result["response"].(map[string]any); ok && response["tools"] != nil {
			found := false
			for _, row := range outputRows(response["tools"]) {
				if firstString(mapValue(row), "name") == tool {
					found = true
					break
				}
			}
			if !found {
				return unknownSchemaToolGuidance(tool, target)
			}
		}
	}
	return s.withSchemaContractMetadata(result)
}

// retiredExecuteFacadeMessage explains the retirement of the direct execute
// facade to a client that still calls it.
const retiredExecuteFacadeMessage = "the direct execute facade is no longer public; use search, then exec for writes and ro for reads"

// retiredExecuteFacadeResult is the answer for a public call of the direct
// execute facade. The facade is not public any more: it invites one tool call
// per request instead of one script that batches the calls, and its name
// costs more tokens per call than exec and ro. The internal dispatcher stays.
func retiredExecuteFacadeResult() map[string]any {
	return map[string]any{
		"status": "failed",
		"error": map[string]any{
			"code":    "execute_facade_retired",
			"message": retiredExecuteFacadeMessage,
		},
	}
}

func (s *Server) appsSDKCallMCP(r *http.Request, name string, args map[string]any) any {
	if err := validateToolOutputDetail(args["detail"]); err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}
	}
	target := firstString(args, "target", "server_id", "agent_id")
	toolName := firstString(args, "tool", "tool_name", "name")
	// A code-only call is the old transport spelling of exec. A call that
	// mixes code with routing arguments is refused before anything runs, so
	// a caller can never be unsure which path executed. This mirrors
	// authorizeExecuteFacade, which refuses the same mixed call.
	if code := firstString(args, "code"); code != "" {
		if target != "" || toolName != "" {
			return map[string]any{"status": "failed", "error": "execute accepts either code or target/tool, not both"}
		}
		response, status := s.callCodeModeTool(r, args)
		if status >= http.StatusBadRequest {
			return response
		}
		return response
	}
	// The direct routing form of this facade is no longer public. It invites
	// one tool call per request instead of one script that batches the calls,
	// and its name costs more tokens per call than exec and ro. The internal
	// dispatcher stays: ro, exec, the relay and the agent routes call
	// executeMCPTool directly.
	result := retiredExecuteFacadeResult()
	result["server_id"] = target
	return result
}

func resourceReceiptInputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"uri": map[string]any{"type": "string", "minLength": 1}},
		"required":             []string{"uri"},
		"additionalProperties": false,
	}
}

func resourceReceiptOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"uri":           map[string]any{"type": "string"},
			"mime_type":     map[string]any{"type": "string"},
			"byte_size":     map[string]any{"type": "integer", "minimum": 0},
			"sha256":        map[string]any{"type": "string"},
			"content_count": map[string]any{"type": "integer", "minimum": 0},
			"ok":            map[string]any{"type": "boolean"},
			"error": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code":    map[string]any{"type": "string"},
					"message": map[string]any{"type": "string"},
				},
				"required":             []string{"code", "message"},
				"additionalProperties": false,
			},
		},
		"required":             []string{"uri", "mime_type", "byte_size", "sha256", "content_count", "ok"},
		"additionalProperties": false,
	}
}

func appsSDKTools() []map[string]any {
	readScopes := []string{"gptadmin.read"}
	execScopes := []string{"gptadmin.read", "gptadmin.exec"}
	readSecurity := []map[string]any{{"type": "oauth2", "scopes": readScopes}}
	execSecurity := []map[string]any{{"type": "oauth2", "scopes": execScopes}}
	readMeta := map[string]any{
		"securitySchemes":                readSecurity,
		"openai/toolInvocation/invoking": "Loading…",
		"openai/toolInvocation/invoked":  "Loaded.",
	}
	execMeta := map[string]any{
		"securitySchemes":                execSecurity,
		"openai/toolInvocation/invoking": "Running…",
		"openai/toolInvocation/invoked":  "Done.",
	}
	renderMeta := map[string]any{
		"securitySchemes":                readSecurity,
		"ui":                             map[string]any{"resourceUri": "ui://widget/admin-v3.html", "visibility": []string{"model", "app"}},
		"openai/outputTemplate":          "ui://widget/admin-v3.html",
		"openai/widgetAccessible":        true,
		"openai/toolInvocation/invoking": "Opening Bez Hands…",
		"openai/toolInvocation/invoked":  "Bez Hands ready.",
	}
	tools := []map[string]any{
		{
			"name":            "ui",
			"title":           "Open UI",
			"description":     "Open Bez Hands's interactive server/tool selector.",
			"inputSchema":     map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
			"outputSchema":    map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"type": "string"}, "app": map[string]any{"type": "string"}, "server_count": map[string]any{"type": "integer"}, "servers": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": true}}, "hint": map[string]any{"type": "string"}}, "required": []string{"status", "app"}, "additionalProperties": true},
			"annotations":     map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
			"securitySchemes": readSecurity,
			"_meta":           renderMeta,
		},
		{
			"name":            "resource_receipt",
			"title":           "Resource read receipt",
			"description":     "Read one resource receipt: URI, MIME type, bytes, SHA-256, content count, status. Never returns contents.",
			"inputSchema":     resourceReceiptInputSchema(),
			"outputSchema":    resourceReceiptOutputSchema(),
			"annotations":     map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
			"securitySchemes": readSecurity,
			"_meta":           readMeta,
		},
		{
			"name":            "discover",
			"title":           "Discover",
			"description":     "Find hosts and children by name/ref. Query password, secret or API key for secret_request. Setup help: control:hub control_catalog(section=deployment).",
			"inputSchema":     map[string]any{"type": "object", "properties": map[string]any{"detail": toolOutputDetailSchema(), "query": map[string]any{"type": "string"}, "status": map[string]any{"type": "string"}, "client": connectorClientSchema()}, "additionalProperties": false},
			"outputSchema":    map[string]any{"type": "object", "properties": map[string]any{"servers": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": true}}}, "required": []string{"servers"}, "additionalProperties": true},
			"annotations":     map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
			"securitySchemes": readSecurity,
			"_meta":           readMeta,
		},
		{
			"name":            "approve_pending_server",
			"title":           "Approve ShellMCP device",
			"description":     "Approve a device waiting for enrollment. server_id: exact shell:<name> from pending_approvals or pending. Only on the user's explicit request.",
			"inputSchema":     map[string]any{"type": "object", "properties": map[string]any{"server_id": map[string]any{"type": "string"}}, "required": []string{"server_id"}, "additionalProperties": false},
			"outputSchema":    map[string]any{"type": "object", "additionalProperties": true},
			"annotations":     map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false},
			"securitySchemes": execSecurity,
			"_meta":           execMeta,
		},
		{
			"name": "settings_schema", "title": "Hub settings schema", "description": "Describe the unified typed Hub settings registry.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}, "outputSchema": map[string]any{"type": "object", "additionalProperties": true},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}, "securitySchemes": readSecurity, "_meta": readMeta,
		},
		{
			"name": "settings_get", "title": "Hub settings", "description": "Read Hub settings.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}, "outputSchema": map[string]any{"type": "object", "additionalProperties": true},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}, "securitySchemes": readSecurity, "_meta": readMeta,
		},
		{
			"name": "settings_set", "title": "Update Hub settings", "description": "Update persisted Hub settings.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"settings": map[string]any{"type": "object", "additionalProperties": true}}, "required": []string{"settings"}, "additionalProperties": false}, "outputSchema": map[string]any{"type": "object", "additionalProperties": true},
			"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": false}, "securitySchemes": execSecurity, "_meta": execMeta,
		},
		{
			"name":            "schema",
			"title":           "Schema",
			"description":     "Read profile instructions and exact tool schema. full preserves tool selection. Reuse call_ref or context.",
			"inputSchema":     map[string]any{"type": "object", "properties": map[string]any{"target": map[string]any{"type": "string"}, "tool": map[string]any{"type": "string"}, "detail": toolOutputDetailSchema()}, "required": []string{"target"}, "additionalProperties": false},
			"outputSchema":    map[string]any{"type": "object", "properties": map[string]any{"server_id": map[string]any{"type": "string"}, "status": map[string]any{"type": "string"}, "response": map[string]any{"type": "object", "description": "Optional tool-list cache/debug metadata: schema_version and schema_digest_sha256.", "additionalProperties": true}}, "additionalProperties": true},
			"annotations":     map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
			"securitySchemes": readSecurity,
			"_meta":           readMeta,
		},
		{
			"name":        "inspect",
			"title":       "Inspect",
			"description": "Read a bounded file or directory on a shell target; no command execution.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"target":    map[string]any{"type": "string", "description": "Explicit shell:* server id"},
				"action":    map[string]any{"type": "string", "enum": []string{"read_file", "list_directory"}},
				"path":      map[string]any{"type": "string"},
				"max_bytes": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": 67108864},
			}, "required": []string{"target", "action", "path"}, "additionalProperties": false},
			"outputSchema":    map[string]any{"type": "object", "additionalProperties": true},
			"annotations":     map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
			"securitySchemes": readSecurity,
			"_meta":           readMeta,
		},
		{
			"name":        "fleetExec",
			"title":       "Fleet execute",
			"description": "Run one command across multiple ShellMCP targets; returns per-target approvals, then one parent task.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"servers":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Shell server names or shell:* ids; omit for all online shell agents."},
				"cmd":             map[string]any{"type": "string"},
				"cwd":             map[string]any{"type": []string{"string", "null"}},
				"timeout":         map[string]any{"type": []string{"integer", "null"}},
				"approval_ids":    map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Per-server approval IDs from a previous fleetExec call."},
				"idempotency_key": map[string]any{"type": "string", "minLength": 1, "maxLength": idempotencyKeyMax},
			}, "required": []string{"cmd"}, "additionalProperties": false},
			"outputSchema":    map[string]any{"type": "object", "additionalProperties": true},
			"annotations":     map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": true},
			"securitySchemes": execSecurity,
			"_meta":           execMeta,
		},
		jobToolDefinition(readSecurity, readMeta),
	}
	tools = append(append(tools, expandToolDefinition(readSecurity, readMeta)), secretAppsTools()...)
	for _, tool := range tools {
		if firstString(tool, "name") != "ui" {
			meta := cloneMap(mapValue(tool["_meta"]))
			delete(meta, "openai/toolInvocation/invoking")
			delete(meta, "openai/toolInvocation/invoked")
			tool["_meta"] = meta
		}
	}
	return instructionAwareFacadeTools(tools)
}

const startupInstructionsResourceURI = "gptadmin://startup-instructions"

func (s *Server) appsSDKResourcesList() map[string]any {
	return map[string]any{"resources": []map[string]any{
		{"uri": startupInstructionsResourceURI, "name": "Bez Hands startup instructions", "description": "Operational guidance for Bez Hands system administration; permissions and approvals remain authoritative.", "mimeType": "text/markdown"},
		{
			"uri":         "ui://widget/admin-v3.html",
			"name":        "Bez Hands dashboard widget",
			"title":       "Bez Hands MCP",
			"description": "Interactive Bez Hands dashboard for servers, tools, shell commands, and jobs.",
			"mimeType":    "text/html;profile=mcp-app",
			"_meta":       appsSDKWidgetMeta(),
		},
		{"uri": "gptadmin://servers", "name": "Bez Hands servers", "mimeType": "application/json"},
	}}
}

func appsSDKWidgetMeta() map[string]any {
	connectDomains := []string{"https://became.bezrabotnyi.com", "https://mcp.bezrabotnyi.com", "https://your-subdomain.t.became.bezrabotnyi.com"}
	resourceDomains := []string{"https://your-subdomain.t.became.bezrabotnyi.com", "https://became.bezrabotnyi.com", "https://persistent.oaistatic.com"}
	return map[string]any{
		"ui": map[string]any{
			"domain":        "https://your-subdomain.t.became.bezrabotnyi.com",
			"prefersBorder": true,
			"csp":           map[string]any{"connectDomains": connectDomains, "resourceDomains": resourceDomains},
		},
		"openai/widgetDescription":   "Interactive Bez Hands dashboard for selecting MCP servers, listing tools, running calls, and polling jobs.",
		"openai/widgetPrefersBorder": true,
		"openai/widgetDomain":        "https://your-subdomain.t.became.bezrabotnyi.com",
		"openai/widgetCSP":           map[string]any{"connect_domains": connectDomains, "resource_domains": resourceDomains, "redirect_domains": []string{"https://became.bezrabotnyi.com", "https://your-subdomain.t.became.bezrabotnyi.com"}},
	}
}

func (s *Server) appsSDKResourceRead(r *http.Request, uri string) map[string]any {
	if isMCPSchemaResourceURI(uri) {
		return s.schemaResourceRead(r, uri)
	}
	if isContextPluginResourceURI(uri) {
		return contextPluginResourceRead(uri)
	}
	if strings.HasPrefix(uri, "gptadmin://task/") {
		return s.taskOutputResourceRead(r, uri, "")
	}
	if uri == startupInstructionsResourceURI {
		return s.startupInstructionsResourceRead(r, uri)
	}
	if uri == "gptadmin://servers" || uri == "gptadmin://agents" {
		servers := s.resourceServersForRequest(r)
		b, _ := json.Marshal(map[string]any{"servers": servers})
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "application/json", "text": string(b)}}}
	}
	if uri != "ui://widget/admin-v3.html" {
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "unknown Bez Hands resource"}}}
	}
	return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/html;profile=mcp-app", "text": appsSDKWidgetHTML(s.origin(r)), "_meta": appsSDKWidgetMeta()}}}
}

func (s *Server) appsSDKResourceReceipt(r *http.Request, uri string) map[string]any {
	failure := func(code, message string, contentCount int) map[string]any {
		return map[string]any{
			"uri":           uri,
			"mime_type":     "",
			"byte_size":     0,
			"sha256":        "",
			"content_count": contentCount,
			"ok":            false,
			"error":         map[string]any{"code": code, "message": message},
		}
	}
	if uri == "" {
		return failure("invalid_uri", "resource uri is required", 0)
	}
	if uri != startupInstructionsResourceURI && uri != "gptadmin://servers" && uri != "gptadmin://agents" && uri != "ui://widget/admin-v3.html" && !isMCPSchemaResourceURI(uri) && !isContextPluginResourceURI(uri) {
		return failure("resource_not_found", "unknown Bez Hands resource", 0)
	}
	if isContextPluginResourceURI(uri) {
		if _, _, ok := contextPluginResource(uri); !ok {
			return failure("resource_not_found", "unknown Bez Hands context skill", 0)
		}
	}
	contents, ok := s.appsSDKResourceRead(r, uri)["contents"].([]map[string]any)
	if !ok || len(contents) != 1 {
		return failure("invalid_resource_result", "resource read did not return exactly one content item", len(contents))
	}
	content := contents[0]
	if firstString(content, "uri") != uri {
		return failure("resource_uri_mismatch", "resource read returned a different uri", 1)
	}
	payload := firstString(content, "text", "blob")
	if payload == "" {
		return failure("empty_resource", "resource read returned no text or blob payload", 1)
	}
	digest := sha256.Sum256([]byte(payload))
	return map[string]any{
		"uri":           uri,
		"mime_type":     firstString(content, "mimeType", "mime_type"),
		"byte_size":     len([]byte(payload)),
		"sha256":        hex.EncodeToString(digest[:]),
		"content_count": len(contents),
		"ok":            true,
	}
}

// Only an actual protocol read delivers the selected document. A metadata-only
// receipt internally reads the same resource to hash it and must not acknowledge it.
func (s *Server) protocolResourceRead(r *http.Request, uri string) map[string]any {
	if uri == startupInstructionsResourceURI && s.cfg.InstructionContextRequired && s.cfg.InstructionSessionReceipts {
		set, _, err := s.instructionDocument(r)
		if err == nil {
			s.rememberInstructionReceipt(r, set)
			return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/markdown", "text": set.Content}}}
		}
	}
	return s.appsSDKResourceRead(r, uri)
}

func (s *Server) startupInstructionsResourceRead(r *http.Request, uri string) map[string]any {
	return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/markdown", "text": s.startupInstructionsTextForRequest(r)}}}
}

func appsSDKWidgetHTML(origin string) string {
	return `<!doctype html>
<html>
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>BezHands MCP</title>
<style>
:root{color-scheme:dark;--bg:#070a12;--card:#0f1623;--card2:#111827;--line:#243244;--text:#dbeafe;--muted:#94a3b8;--ok:#22c55e;--warn:#f59e0b;--bad:#fb7185;--accent:#8b5cf6;--accent2:#38bdf8}
*{box-sizing:border-box}body{margin:0;background:linear-gradient(135deg,#050711,#0b1020);color:var(--text);font:13px/1.45 ui-sans-serif,system-ui,-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;padding:10px}.wrap{display:grid;gap:10px}.card{background:rgba(15,22,35,.95);border:1px solid var(--line);border-radius:14px;padding:12px;box-shadow:0 10px 30px rgba(0,0,0,.22)}.top{display:flex;align-items:center;gap:10px}.logo{font-weight:800;color:#fff;font-size:16px}.pill{font-size:11px;color:#c4b5fd;border:1px solid #4c1d95;background:#2e1065;border-radius:999px;padding:2px 8px}.muted{color:var(--muted)}.grid{display:grid;grid-template-columns:minmax(210px,.9fr) minmax(260px,1.1fr);gap:10px}@media(max-width:720px){.grid{grid-template-columns:1fr}}button,input,select,textarea{font:inherit}button{border:1px solid var(--line);background:#172033;color:var(--text);border-radius:9px;padding:7px 10px;cursor:pointer}button:hover{border-color:var(--accent2);color:white}button.primary{background:linear-gradient(135deg,#4f46e5,#7c3aed);border-color:#6d5dfc}.row{display:flex;gap:7px;align-items:center;flex-wrap:wrap}.stack{display:grid;gap:8px}.list{display:grid;gap:6px;max-height:310px;overflow:auto}.item{border:1px solid var(--line);background:var(--card2);border-radius:10px;padding:8px;cursor:pointer}.item:hover,.item.sel{border-color:var(--accent2)}.title{font-weight:700}.small{font-size:11px}.ok{color:var(--ok)}.bad{color:var(--bad)}.warn{color:var(--warn)}input,select,textarea{width:100%;border:1px solid var(--line);background:#08111f;color:var(--text);border-radius:9px;padding:8px}textarea{min-height:96px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px;resize:vertical}.pre{white-space:pre-wrap;word-break:break-word;font:12px/1.35 ui-monospace,SFMono-Regular,Menlo,monospace;color:#bfdbfe;background:#06101e;border:1px solid var(--line);border-radius:10px;padding:9px;max-height:260px;overflow:auto}.kv{display:grid;grid-template-columns:auto 1fr;gap:3px 8px}.dot{width:8px;height:8px;border-radius:99px;background:var(--ok);display:inline-block}.dot.w{background:var(--warn)}.dot.b{background:var(--bad)}
</style>
</head>
<body>
<div class="wrap">
  <div class="card top"><span id="dot" class="dot"></span><div><div class="logo">BezHands MCP</div><div id="status" class="muted small">loading...</div></div><span class="pill">Apps SDK</span><button id="refresh" style="margin-left:auto">Refresh</button></div>
  <div class="grid">
    <div class="card stack"><div class="row"><button id="serversBtn" class="primary">Servers</button></div><input id="filter" placeholder="filter servers..."><div id="servers" class="list"></div></div>
    <div class="card stack"><div class="kv small"><div class="muted">Target</div><div id="target">—</div><div class="muted">Tools</div><div id="toolCount">—</div></div><select id="tool"></select><textarea id="args" spellcheck="false">{}</textarea><div class="row"><button id="listTools">List tools</button><button id="call" class="primary">Call tool</button><button id="poll" style="display:none">Poll job</button></div><div id="out" class="pre">Waiting for tool result...</div></div>
  </div>
</div>
<script>
(function(){
var ORIGIN='` + html.EscapeString(origin) + `';
var state={servers:[],target:'',tools:[],job_id:''};
var seq=1,pending={};
function el(id){return document.getElementById(id)}
function setStatus(t,k){el('status').textContent=t;el('dot').className='dot'+(k==='w'?' w':k==='b'?' b':'')}
function redact(v){var re=/(token|secret|password|authorization|bearer|api[_-]?key|jwt)/i;if(Array.isArray(v))return v.map(redact);if(v&&typeof v==='object'){var o={};Object.keys(v).forEach(function(k){o[k]=re.test(k)?'***':redact(v[k])});return o}if(typeof v==='string'&&/Bearer\s+/.test(v))return v.replace(/Bearer\s+\S+/g,'Bearer ***');return v}
function pretty(v){try{return JSON.stringify(redact(v),null,2)}catch(e){return String(v)}}
function show(v){el('out').textContent=pretty(v);var j=v&&((v.structuredContent&&v.structuredContent.job_id)||v.job_id||(v.response&&v.response.job_id));if(j){state.job_id=j;el('poll').style.display='inline-block'}}
function resize(){try{if(window.openai&&window.openai.notifyIntrinsicHeight)window.openai.notifyIntrinsicHeight(Math.min(document.body.scrollHeight+8,760))}catch(e){}}
function rpc(method,params){return new Promise(function(resolve,reject){var id=seq++;pending[id]={resolve:resolve,reject:reject};window.parent.postMessage({jsonrpc:'2.0',id:id,method:method,params:params||{}},'*');setTimeout(function(){if(pending[id]){delete pending[id];reject(new Error('MCP Apps bridge timeout'))}},30000)})}
window.addEventListener('message',function(event){if(event.source!==window.parent)return;var m=event.data||{};if(m.id&&pending[m.id]){var p=pending[m.id];delete pending[m.id];if(m.error)p.reject(m.error);else p.resolve(m.result);return}if(m.jsonrpc==='2.0'&&m.method==='ui/notifications/tool-result'){show(m.params||{});setStatus('tool result','');resize()}if(m.jsonrpc==='2.0'&&m.method==='ui/notifications/tool-input'){setStatus('tool input','w')}});
async function callTool(name,args){setStatus('calling '+name+'...','w');var r;if(window.openai&&window.openai.callTool){r=await window.openai.callTool(name,args||{})}else{r=await rpc('tools/call',{name:name,arguments:args||{}})}var sc=(r&&r.structuredContent)||r;show(sc);setStatus('ready','');resize();return sc}
function normalizeResult(r,key){if(!r)return[];if(r[key])return r[key];if(r.structuredContent&&r.structuredContent[key])return r.structuredContent[key];if(r.response&&r.response[key])return r.response[key];return[]}
function renderServers(items){var q=el('filter').value.toLowerCase();var box=el('servers');box.innerHTML='';items.filter(function(a){return !q||pretty(a).toLowerCase().indexOf(q)>=0}).forEach(function(a){var id=a.agent_id||a.server_id||a.id||'';var d=document.createElement('div');d.className='item'+(id===state.target?' sel':'');d.innerHTML='<div class="title">'+id.replace(/&/g,'&amp;').replace(/</g,'&lt;')+'</div><div class="small muted">'+(a.status||'')+' · '+(a.kind||'')+' · '+(a.name||'')+'</div>';d.onclick=function(){state.target=id;el('target').textContent=id;renderServers(items);listTools()};box.appendChild(d)});resize()}
async function loadServers(){var r=await callTool('discover',{});state.servers=normalizeResult(r,'servers');renderServers(state.servers);return state.servers}
async function listTools(){if(!state.target){setStatus('choose target','w');return}var r=await callTool('schema',{target:state.target});var tools=normalizeResult(r.response||r,'tools');state.tools=tools;el('toolCount').textContent=String(tools.length);var sel=el('tool');sel.innerHTML='';tools.forEach(function(t){var o=document.createElement('option');o.value=t.name;o.textContent=t.name+(t.description?' — '+t.description.slice(0,80):'');sel.appendChild(o)});if(tools.length){sel.value=tools[0].name;fillArgs()}resize()}
function fillArgs(){var name=el('tool').value;if(name==='shell_exec')el('args').value=JSON.stringify({cmd:'pwd',cwd:null,timeout:30},null,2);else el('args').value='{}'}
async function callSelected(){if(!state.target){setStatus('choose target','w');return}var args={};try{args=JSON.parse(el('args').value||'{}')}catch(e){setStatus('bad JSON: '+e.message,'b');return}await callTool('execute',{target:state.target,tool:el('tool').value,args:args})}
async function poll(){if(!state.job_id){setStatus('no job','w');return}await callTool('job',{id:state.job_id,ack:false})}
el('refresh').onclick=loadServers;el('serversBtn').onclick=loadServers;el('filter').oninput=function(){renderServers(state.servers)};el('listTools').onclick=listTools;el('call').onclick=callSelected;el('poll').onclick=poll;el('tool').onchange=fillArgs;
try{setStatus('ready at '+ORIGIN,'');var initial=(window.openai&&(window.openai.toolOutput||window.openai.toolResponseMetadata));if(initial)show(initial);loadServers().catch(function(e){setStatus(String(e.message||e),'b');show({error:String(e.message||e)})})}catch(e){setStatus(String(e),'b');show({error:String(e)})}
})();
</script>
</body>
</html>`
}

func (s *Server) verifyBearerJWTFromRequest(r *http.Request) (map[string]any, error) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		if auth == "" {
			return nil, errors.New("missing authorization header")
		}
		return nil, errors.New("unsupported authorization scheme")
	}
	tok := strings.TrimSpace(auth[7:])
	if tok == "" {
		return nil, errors.New("empty bearer token")
	}
	return s.verifyJWTForRequest(r, tok)
}

func (s *Server) verifyJWTForRequest(r *http.Request, token string) (map[string]any, error) {
	if offlineShellMCP(r) && !strings.HasPrefix(token, "gptk_") && strings.Count(token, ".") != 2 {
		return nil, errors.New("offline shell requires a durable bearer or signed OAuth JWT")
	}
	browserTokenID, _ := r.Context().Value(browserGrepMeshConsentContextKey{}).(string)
	claims, managed, stateErr := s.verifyManagedMCPTokenForBrowserChecked(token, browserTokenID)
	if stateErr != nil {
		return nil, stateErr
	}
	if !managed {
		// A revoked/unknown managed credential is a local denial, not an
		// OAuth bearer whose verification should be sent to another node.
		if strings.HasPrefix(token, "gptk_") {
			return nil, errors.New("invalid managed MCP bearer")
		}
		if s.effectiveAuthMode() == "reader" {
			local, decision := s.verifySignedConnection(token)
			if decision == admissionGranted {
				return local, nil
			}
			// Only the leader's answer now can outweigh a known revocation, not
			// what it confirmed some minutes ago.
			ask := s.verifyNodeWriterBearer
			if decision == admissionRevoked {
				ask = func(r *http.Request, token string) (map[string]any, error) {
					return s.verifyNodeWriterBearerAttempt(r, token, true)
				}
			}
			delegated, err := ask(r, token)
			if err == nil {
				return delegated, nil
			}
			if decision == admissionRevoked {
				return nil, errConnectionRevoked
			}
			var failure *nodeBearerAdmissionError
			if !s.cfg.ReaderOfflineSharedSigner || !errors.As(err, &failure) || !failure.offlineEligible || !s.readerOfflineAuthReady() {
				return nil, err
			}
		}
		var err error
		claims, err = s.verifyJWT(token)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		stateErr := s.refreshOAuthClientsStateLocked()
		id := oauthConnectionID(claims)
		client, exists := s.oauthClients[id]
		parent, registered := s.oauthClients[firstString(claims, "client_id")]
		s.mu.Unlock()
		if stateErr != nil {
			return nil, stateErr
		}
		if err := oauthClientDecision(claims, client, exists, parent, registered); err != nil {
			return nil, err
		}
	}
	profile := s.effectiveBearerSecurityProfile()
	expectedIssuer := normalizePublicURL(s.origin(r))
	expected := normalizePublicURL(s.resource(r))
	// Existing pre-contract JWTs without an issuer remain readable until they
	// expire, but every new CLI/OAuth/Admin token carries it and a mismatched
	// issuer is a distinct rejection reason.
	issuer := ""
	if rawIssuer, present := claims["iss"]; present && rawIssuer != nil {
		issuer = strings.TrimSpace(fmt.Sprint(rawIssuer))
	}
	acceptedIssuers := s.acceptedPublicURLs(expectedIssuer)
	acceptedResources := s.acceptedOAuthResourceURLs(r)
	if profile.RequireIssuer && (issuer == "" || !publicURLMatchesAny(issuer, acceptedIssuers)) {
		return nil, errors.New("token issuer does not match this Hub")
	}
	if !profile.RequireIssuer && profile.Mode == processSecurityNormal && issuer != "" && !publicURLMatchesAny(issuer, acceptedIssuers) {
		return nil, errors.New("token issuer does not match this Hub")
	}
	if profile.RequireAudience && (expected == "" || !jwtAudienceMatchesAny(claims["aud"], acceptedResources)) {
		return nil, errors.New("token audience does not match this Hub")
	}
	resource, ok := claims["resource"].(string)
	if profile.RequireResource && (!ok || !publicURLMatchesAny(resource, acceptedResources)) {
		return nil, errors.New("token resource does not match this Hub")
	}
	if profile.RequireScope {
		scope, ok := claims["scope"].(string)
		if !ok || !validJWTScopes(scope) {
			return nil, errors.New("token scope is invalid")
		}
	}
	if profile.RequireSubject {
		sub, ok := claims["sub"].(string)
		if !ok || strings.TrimSpace(sub) == "" {
			return nil, errors.New("token subject is required")
		}
	}
	if profile.RequireIssuedAt {
		if iat := intFromAny(claims["iat"]); iat <= 0 || int64(iat) > time.Now().Unix()+60 {
			return nil, errors.New("token issued-at is invalid")
		}
	}
	if !s.cfg.RelaxAuthChecks {
		if kid, ok := claims["kid"].(string); !ok || strings.TrimSpace(kid) == "" || kid != s.jwtKeyID() {
			return nil, errors.New("token key id is invalid")
		}
	}
	return claims, nil
}

func (s *Server) verifyManagedMCPToken(token string) (map[string]any, bool) {
	return s.verifyManagedMCPTokenForBrowser(token, "")
}

func (s *Server) verifyManagedMCPTokenForBrowser(token, browserTokenID string) (map[string]any, bool) {
	claims, ok, _ := s.verifyManagedMCPTokenForBrowserChecked(token, browserTokenID)
	return claims, ok
}

func (s *Server) verifyManagedMCPTokenForBrowserChecked(token, browserTokenID string) (map[string]any, bool, error) {
	parts := strings.SplitN(token, "_", 3)
	if len(parts) != 3 || parts[0] != "gptk" || parts[1] == "" || parts[2] == "" {
		return nil, false, nil
	}
	digest := sha256.Sum256([]byte(token))
	s.mu.Lock()
	if err := s.refreshManagedMCPStateLocked(); err != nil {
		s.mu.Unlock()
		return nil, false, err
	}
	record, known := s.managedMCP[parts[1]]
	s.mu.Unlock()
	if !known || record.TokenDigest == "" || !hmac.Equal([]byte(record.TokenDigest), []byte(hex.EncodeToString(digest[:]))) {
		return nil, false, nil
	}
	if record.RevokedAt != 0 || (record.TokenKind != "durable" &&
		(record.TokenKind != browserGrepMeshTokenKind || record.ID != browserTokenID || record.ProfileVersion <= 0)) {
		return nil, false, nil
	}
	if record.OwnerDelegate != "" {
		s.mu.Lock()
		err := s.refreshAccessStateLocked()
		valid := record.currentOwnerConsent(s.oauthClients[record.OwnerDelegate], s.accessProfiles, s.now().Unix())
		s.mu.Unlock()
		if err != nil || !valid {
			return nil, false, err
		}
	}
	// Bootstrap grants always expire and remain profile-bound, including when
	// ordinary bearer lifecycle checks are relaxed for compatibility.
	if record.BootstrapDigest != "" || record.ProfileVersion != 0 {
		if record.ExpiresAt <= s.now().Unix() || record.ProfileID == "" {
			return nil, false, nil
		}
		profiles, err := s.accessProfilesSnapshot()
		if err != nil {
			return nil, false, accessStateError("profiles", err)
		}
		if p, exists := profiles[record.ProfileID]; !exists || (record.ProfileVersion != 0 && !record.matchesDelegatedRevision(p)) {
			return nil, false, nil
		}
	}
	if s.effectiveBearerSecurityProfile().EnforceTokenLifecycle && record.ExpiresAt > 0 && !s.now().Before(time.Unix(record.ExpiresAt, 0)) {
		return nil, false, nil
	}
	return map[string]any{
		"sub": "admin", "scope": record.Scope, "access_mode": record.AccessMode,
		"client_id": record.ClientID, "jti": record.ID, "iat": record.IssuedAt, "kid": s.jwtKeyID(),
		"exp": record.ExpiresAt,
		"iss": record.Issuer, "aud": record.Audience, "resource": record.Audience,
		"profile_id": record.ProfileID,
	}, true, nil
}

func (s *Server) jwtKeyID() string {
	if strings.TrimSpace(s.cfg.OAuthKeyID) != "" {
		return strings.TrimSpace(s.cfg.OAuthKeyID)
	}
	return defaultJWTKeyID
}

func validJWTScopes(value string) bool {
	allowed := map[string]bool{"gptadmin.read": true, "gptadmin.inspect": true, "gptadmin.exec": true, "gptadmin.settings.read": true, "gptadmin.settings.write": true, "gptadmin.registry.read": true, "gptadmin.registry.manage": true, "gptadmin.update": true, "offline_access": true}
	for _, scope := range strings.Fields(value) {
		if !allowed[scope] {
			return false
		}
	}
	return strings.TrimSpace(value) != ""
}

func jwtAudienceMatches(value any, expected string) bool {
	switch audience := value.(type) {
	case string:
		return normalizePublicURL(audience) == expected
	case []any:
		for _, item := range audience {
			if candidate, ok := item.(string); ok && normalizePublicURL(candidate) == expected {
				return true
			}
		}
	}
	return false
}

func jwtAudienceMatchesAny(value any, expected []string) bool {
	for _, candidate := range expected {
		if jwtAudienceMatches(value, normalizePublicURL(candidate)) {
			return true
		}
	}
	return false
}

func (s *Server) auditMissingOAuthRegistration(r *http.Request) {
	s.mu.Lock()
	s.addAuditLocked("oauth_authorize_denied", map[string]any{
		"reason": "missing_registration", "method": r.Method, "trace_id": requestTraceID(r),
	})
	s.mu.Unlock()
}

func (s *Server) authAudit(name string, r *http.Request, fields map[string]any) {
	if fields == nil {
		fields = map[string]any{}
	}
	for k, v := range s.requestForAudit(r) {
		fields[k] = v
	}
	s.mu.Lock()
	s.addAuditLocked(name, fields)
	s.mu.Unlock()
	if b, err := json.Marshal(s.maskOutput(nil, fields, false)); err == nil {
		log.Printf("auth_audit name=%s fields=%s", name, string(b))
	}
}

func (s *Server) requestForAudit(r *http.Request) map[string]any {
	if r == nil {
		return map[string]any{}
	}
	fields := map[string]any{
		"method":          r.Method,
		"path":            bootstrapAuditPath(r.URL.Path),
		"raw_query":       queryForAudit(r.URL.RawQuery),
		"host":            r.Host,
		"remote_addr":     r.RemoteAddr,
		"x_forwarded_for": r.Header.Get("X-Forwarded-For"),
		"x_real_ip":       r.Header.Get("X-Real-IP"),
		"user_agent":      r.UserAgent(),
		"referer":         bootstrapAuditReferer(r.Referer()),
		"origin":          r.Header.Get("Origin"),
		"content_type":    r.Header.Get("Content-Type"),
	}
	if principal, ok := s.airlockUIIdentity(r); ok {
		fields["airlock_user_id"] = principal.UserID
		fields["airlock_user_email"] = principal.Email
		fields["auth_kind"] = "airlock_admin"
	}
	fields["authorization"] = redactSecret(r.Header.Get("Authorization"))
	if r.Header.Get("Cookie") != "" {
		fields["cookie"] = "<redacted>"
	}
	return fields
}

func (s *Server) formForAudit(r *http.Request) map[string]any {
	out := map[string]any{}
	if r == nil || r.Form == nil {
		return out
	}
	for k, vals := range r.Form {
		vv := append([]string(nil), vals...)
		if isSensitiveField(k) {
			for i := range vv {
				vv[i] = redactSecret(vv[i])
			}
		}
		if len(vv) == 1 {
			out[k] = vv[0]
		} else {
			out[k] = vv
		}
	}
	return out
}

func (s *Server) secretForAudit(v string) string {
	return redactSecret(v)
}

func isSensitiveField(k string) bool {
	k = strings.ToLower(k)
	return k == "consent" || k == "connection_alias" || strings.Contains(k, "secret") || strings.Contains(k, "password") || strings.Contains(k, "token") || strings.Contains(k, "code") || strings.Contains(k, "verifier")
}

func queryForAudit(raw string) string {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return "<unparseable>"
	}
	for key, entries := range values {
		if isSensitiveField(key) {
			for i := range entries {
				entries[i] = redactSecret(entries[i])
			}
			values[key] = entries
		}
	}
	return values.Encode()
}

func redactSecret(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	return "<redacted len=" + strconv.Itoa(len(v)) + ">"
}

func decodeJWTClaimsUnverified(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return map[string]any{"decode_error": err.Error()}
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return map[string]any{"decode_error": err.Error()}
	}
	return claims
}

func (s *Server) mcpAuth(w http.ResponseWriter, r *http.Request) bool {
	if offlineShellMCP(r) {
		return s.authenticateOfflineShellMCP(w, r)
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		tok := strings.TrimSpace(auth[7:])
		if s.cfg.CtlToken != "" && tok == s.cfg.CtlToken {
			s.markLegacyCtlToken(w)
			if !s.legacyCtlTokenAllowed() {
				s.authAudit("mcp_auth_denied", r, map[string]any{"reason": "legacy ctl token migration deadline passed"})
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.oauthResourceMetadataURL(r)+`", scope="gptadmin.read gptadmin.exec"`)
				writeJSON(w, http.StatusUnauthorized, s.mcpReauthorization(r, "legacy token expired; use OAuth connection"))
				return false
			}
			s.authAudit("mcp_auth_ok", r, map[string]any{"auth_kind": "ctl_token"})
			return true
		}
		claims, configured, stateErr := s.existingMCPBearerClaimsChecked(tok)
		if s.replyAccessStateUnavailable(w, r, stateErr) {
			return false
		}
		if configured {
			s.authAudit("mcp_auth_ok", r, map[string]any{"auth_kind": configuredMCPBearerTokenKind, "client_id": claims["client_id"]})
			*r = *requestWithAuthClaims(r, claims)
			if !s.bindAuthenticatedAccessProfile(w, r, claims) {
				return false
			}
			return true
		}
		if claims, err := s.verifyJWTForRequest(r, tok); err == nil {
			s.authAudit("mcp_auth_ok", r, map[string]any{"auth_kind": "oauth_jwt", "jwt_claims": claims})
			*r = *requestWithAuthClaims(r, claims)
			if !s.bindAuthenticatedAccessProfile(w, r, claims) {
				return false
			}
			return true
		} else {
			if s.replyAccessStateUnavailable(w, r, err) {
				return false
			}
			if nodeBearerUnavailable(err) {
				s.authAudit("mcp_auth_denied", r, nodeBearerUnavailableAuditFields(err))
				writeNodeBearerUnavailable(w, err)
				return false
			}
			s.authAudit("mcp_auth_denied", r, map[string]any{"reason": err.Error(), "jwt_claims_unverified": decodeJWTClaimsUnverified(tok)})
		}
	} else if auth == "" {
		s.authAudit("mcp_auth_denied", r, map[string]any{"reason": "missing authorization header"})
	} else {
		s.authAudit("mcp_auth_denied", r, map[string]any{"reason": "unsupported authorization scheme"})
	}
	if s.authFailureRateLimited(w, r) {
		return false
	}
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.oauthResourceMetadataURL(r)+`", scope="gptadmin.read gptadmin.exec"`)
	writeJSON(w, http.StatusUnauthorized, s.mcpReauthorization(r, "unauthorized"))
	return false
}

func (s *Server) writeCtlUnauthorized(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.oauthResourceMetadataURL(r)+`", scope="gptadmin.read gptadmin.exec"`)
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"detail": "unauthorized",
		"auth": map[string]any{
			"admin_login":          s.origin(r) + "/admin/login",
			"oauth_authorize":      s.origin(r) + "/authorize",
			"oauth_resource_meta":  s.oauthResourceMetadataURL(r),
			"accepts_bearer_token": true,
		},
	})
}

func (s *Server) adminPasswordOK(v string) bool {
	secret := s.cfg.AdminPassword
	if secret == "" && s.legacyCtlTokenAllowed() {
		secret = s.cfg.CtlToken
	}
	return secret != "" && hmac.Equal([]byte(v), []byte(secret))
}

func (s *Server) allowedRedirect(uri string) bool {
	if s.cfg.OAuthPermissiveRedirects && !s.effectiveBearerSecurityProfile().EnforceRedirectAllowlist {
		return uri != ""
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	for _, allowed := range s.cfg.OAuthAllowedRedirects {
		if allowed == uri && validExplicitOAuthRedirect(allowed) {
			return true
		}
	}
	if s.sameOriginOAuthCallback(u) {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if (host == "localhost" || host == "127.0.0.1") && (u.Scheme == "http" || u.Scheme == "https") {
		return true
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "https" {
		return false
	}
	if (host == "chatgpt.com" || strings.HasSuffix(host, ".chatgpt.com")) && strings.HasPrefix(u.Path, "/connector/oauth/") {
		return true
	}
	// Custom GPT Actions use the legacy OpenAI callback shape, not the
	// connector callback. Reuse the strict profile used by the no-PKCE
	// compatibility exception so the two authorization boundaries cannot drift.
	if isCustomGPTActionsCallback(uri) {
		return true
	}
	if host == "opencode.bezrabotnyi.com" && u.Path == "/mcp/oauth/callback" {
		return true
	}
	if isCodexMCPCallback(uri) {
		return true
	}
	return false
}

func isCodexMCPCallback(uri string) bool {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "msg.bezrabotnyi.com") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	const prefix = "/codex-mcp/callback/"
	if !strings.HasPrefix(u.Path, prefix) {
		return false
	}
	token := strings.TrimPrefix(u.Path, prefix)
	if token == "" || len(token) > 128 || strings.Contains(token, "/") {
		return false
	}
	for _, r := range token {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func isHTTPSOAuthRedirect(uri string) bool {
	u, err := url.Parse(uri)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}

func (s *Server) sameOriginOAuthCallback(uri *url.URL) bool {
	if uri == nil || uri.Path != "/connect/callback" || uri.RawQuery != "" || uri.Fragment != "" {
		return false
	}
	for _, raw := range s.acceptedPublicURLs(s.cfg.PublicOrigin) {
		origin, err := url.Parse(strings.TrimRight(raw, "/"))
		if err != nil || origin.Scheme == "" || origin.Host == "" {
			continue
		}
		if uri.Scheme == origin.Scheme && strings.EqualFold(uri.Host, origin.Host) {
			return true
		}
	}
	return false
}

func (s *Server) allowedResource(resource string, r *http.Request) bool {
	if s.cfg.OAuthPermissiveResources && !s.effectiveBearerSecurityProfile().EnforceResourceAllowlist {
		return true
	}
	return publicURLMatchesAny(resource, s.acceptedOAuthResourceURLs(r))
}

func pkceOK(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return hmac.Equal([]byte(b64url(sum[:])), []byte(challenge))
}

// validPKCEParameters accepts RFC 7636 S256 for every OAuth client. The sole
// no-PKCE exception is the exact legacy Custom GPT Actions callback profile;
// it is deliberately not a generic redirect/client exception. Authorization
// codes remain one-time and bound to client, redirect URI, and resource in
// oauthToken.
func validPKCEParameters(challenge, method, redirectURI string) bool {
	challenge = strings.TrimSpace(challenge)
	method = strings.TrimSpace(method)
	if challenge != "" || method != "" {
		return challenge != "" && method == "S256"
	}
	return isCustomGPTActionsCallback(redirectURI)
}

func isCustomGPTActionsCallback(uri string) bool {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "chat.openai.com") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	const prefix = "/aip/g-"
	const suffix = "/oauth/callback"
	if !strings.HasPrefix(u.Path, prefix) || !strings.HasSuffix(u.Path, suffix) {
		return false
	}
	gptID := strings.TrimSuffix(strings.TrimPrefix(u.Path, prefix), suffix)
	return gptID != "" && !strings.Contains(gptID, "/")
}

func (s *Server) signJWT(claims map[string]any) (string, error) {
	pb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return s.signJWTSegment(map[string]any{"alg": "HS256", "typ": "JWT"}, b64url(pb))
}

func (s *Server) signJWTSegment(header map[string]any, payload string) (string, error) {
	if s.cfg.OAuthClientSecret == "" {
		return "", errors.New("OAuth client secret is not configured")
	}
	hb, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	unsigned := b64url(hb) + "." + payload
	mac := hmac.New(sha256.New, []byte(s.cfg.OAuthClientSecret))
	_, _ = mac.Write([]byte(unsigned))
	return unsigned + "." + b64url(mac.Sum(nil)), nil
}

func (s *Server) verifyJWT(token string) (map[string]any, error) {
	if claims, ok := s.verifyManagedMCPToken(token); ok {
		return claims, nil
	}
	if s.cfg.OAuthClientSecret == "" {
		return nil, errors.New("OAuth client secret is not configured")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid jwt")
	}
	var header struct {
		Alg string `json:"alg"`
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(headerBytes, &header) != nil || header.Alg != "HS256" {
		return nil, errors.New("unsupported jwt algorithm")
	}
	unsigned := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, []byte(s.cfg.OAuthClientSecret))
	_, _ = mac.Write([]byte(unsigned))
	if !hmac.Equal([]byte(b64url(mac.Sum(nil))), []byte(parts[2])) {
		return nil, errors.New("invalid signature")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, err
	}
	exp := intFromAny(claims["exp"])
	profile := s.effectiveBearerSecurityProfile()
	if exp <= 0 && profile.RequireExpiry {
		return nil, errors.New("token expiry is required")
	}
	if profile.RequireExpiry && s.now().Unix() > int64(exp) {
		return nil, errors.New("token expired")
	}
	if jti, _ := claims["jti"].(string); jti != "" {
		s.mu.Lock()
		if err := s.refreshManagedMCPStateLocked(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		record, known := s.managedMCP[jti]
		s.mu.Unlock()
		if known && record.RevokedAt != 0 {
			return nil, errors.New("token revoked")
		}
		if known {
			claims["connection_id"] = stableManagedConnectionID(record)
		}
		if known && record.ProfileID != "" {
			claims["profile_id"] = record.ProfileID
		}
	}
	return claims, nil
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func postJSON(ctx context.Context, client *http.Client, base, p, token string, payload any) (*http.Response, []byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return nil, nil, err
	}
	u.Path = path.Join(u.Path, p)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	resp.Body.Close()
	return resp, body, nil
}
