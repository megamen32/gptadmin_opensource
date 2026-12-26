# Documentation map

BezHands was formerly called GPTAdmin. Server means Hub, Client means Shell MCP,
and Node combines Server and Client; an AI MCP client is a different client.
BezHarness was formerly called Agent Herder. Technical identifiers and existing
links retain their current names until migrated.

This is the canonical entry-point map for the supported product paths. Start
with [Getting Started](./GETTING_STARTED.md); the other pages are contracts or
operational references, not competing quickstarts. Changes to a supported path
must update the relevant section here and the [Changelog](../CHANGELOG.md).

| Product path | Canonical page | What it covers |
| --- | --- | --- |
| First install and Hub URL | [Getting Started](./GETTING_STARTED.md) | Install, Tunnel, first connection and harmless action |
| Node and executor architecture | [Unified Node architecture](./UNIFIED_NODE_ARCHITECTURE.md) and [ShellMCP](./SHELLMCP.md) | The two supported artifacts, roles and executor boundary |
| Deployment topology | [Topology roadmap](./TOPOLOGY_ROADMAP.md) and [Peer routing](./NODE_PEER_ROUTING.md) | Network links, delegated authority and acceptance status |
| MCP clients | [Integrations](./INTEGRATIONS.md) | Codex, Claude-compatible clients and MCP connection flow |
| Calling chat and connection | [Caller context](./CALLER_CONTEXT.md) | Unverified chat id from client metadata: what a child MCP and the call log receive |
| Password sync with Bitwarden | [Bitwarden sync](./BITWARDEN.md) | Shared logins as agent secrets, write-back of promoted passwords, setting and limits |
| New MCP servers, older clients | [Servers for older clients](./MCP_SERVERS_FOR_OLD_CLIENTS.md) | How a 2026-07-28-only child reaches Codex, OpenCode and scripts: questions, Tasks, continuation, limits |
| Browser extension | [Extension SDK](./EXTENSION_SDK.md) and [Integrations](./INTEGRATIONS.md) | OAuth browser handoff and extension-facing MCP contract |
| ChatGPT Custom GPT | [Integrations](./INTEGRATIONS.md) | Canonical `/actions/openapi.yaml`, `/mcp-relay/*`, OAuth/Bearer and external certification boundary |
| Integration control contract | [Integration control](./INTEGRATION_CONTROL_CONTRACT.md) | Current discover/schema/execute mapping, policy and retry semantics |
| Admin profiles | [Admin profiles](./ADMIN_PROFILES.md) | Instructions, targets, tools, client bindings and private references |
| Network proxy and Tunnel | [Network proxy](./NETWORK_PROXY.md) | Grants, tickets, revoke and data-plane threat model |
| Observability | [Observability](./OBSERVABILITY.md) | Request correlation, bounded metrics, OTLP export and evidence boundary |
| Security policies | [Security](./SECURITY_DOCS.md) and [Auth simplification](./AUTH_SIMPLIFICATION.md) | AdminPassword, OAuth bearer, legacy CTL migration, MFA, policy and audit boundaries |
| Access without the leading node | [Signed connection rights](./CONNECTION_RIGHTS.md) | Local admission, revocation delay, executor key and rollback |
| File sharing and recovery | [File backups](./FILE_BACKUPS.md) and [Backup/restore](./BACKUP_RESTORE.md) | Managed roots, backup metadata, restore and cleanup |
| Reference deployments | [Deployment blueprints](./DEPLOYMENT_BLUEPRINTS.md) | Small-team, home-lab and production trade-offs/runbooks |
| Feedback and roadmap evidence | [Feedback loop](./FEEDBACK_LOOP.md) | Design-partner intake, support/incident signals and quarterly review |
| Open-core boundary | [Open-core plan](./OPEN_CORE_PLAN.md) | Self-hosted core, optional hosted/support convenience and portability guarantees |
| Release and updates | [Supply chain](./SUPPLY_CHAIN.md) and [Failover](./FAILOVER.md) | Manifest, SBOM, provenance, canary and rollback evidence |
| Release runtime acceptance | [Release acceptance](./RELEASE_ACCEPTANCE.md) | Clean install, real Custom GPT/MCP execution, tmpfs file roundtrip, update, reconnect and rollback definition of done |
| Safe delivery canary | [Canary acceptance](./CANARY_ACCEPTANCE.md) | Disposable real-Hub version swap, reconnect and bad-candidate rollback |
| Live deployment acceptance | [Live acceptance runner](./LIVE_ACCEPTANCE.md) | Secret-safe endpoint, OAuth, OpenAPI and MCP smoke before deeper host/client gates |

## Evidence boundary

The repository tests and Docker drills validate implementation contracts. They
do not silently certify a real macOS/Windows/Android host, public Tunnel,
ChatGPT client, external OIDC provider, OTLP collector, tagged GitHub run or
physical fallback host. Those results belong in an immutable acceptance
artifact and must be linked from the worklog before a milestone is marked
complete.
