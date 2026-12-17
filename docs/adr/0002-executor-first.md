# Move computation to the data
**Уточнение 17 декабря 2026:** [ADR 0005](0005-client-operation-records.md) заменяет положения об устройстве постоянного хранения операций и результатов: целевым единственным хранилищем становится исполняющий Клиент, а не Сервер или кворум. Приведённая ниже подтверждённая базовая реализация Server content store остаётся историческим описанием текущего состояния, не целевой нормой. Остальные решения этого ADR сохраняются.

2026-12-13 · Decision: process results on the machine that owns the data whenever possible. The mechanisms below are design targets unless marked as verified.

## BezHands: one result contract, distributed storage

The Server authorizes and routes requests. Each Client filters its own data. The Server merges bounded answers, identifies their origin and reports missing peers. For example, a query over 10, 5 and 20 GB of logs should transfer matching excerpts, not 35 GB of logs. This is an illustration, not a benchmark. Central indexing would waste bandwidth and put the Server's 1 GiB memory budget at risk.

| Input or operation | Preferred handling at the source |
| --- | --- |
| Small result | Return the useful value in full. Keep diagnostics opt-in. |
| Large text | Automatically retain safe output locally within configured quotas. Return a preview and an authorized reference for search or exact reads. |
| One-off lookup | Stream a scan when cheaper than building an index. |
| Repeated text queries | Build a local SQLite FTS5 index on demand and rank excerpts with BM25. |
| Large JSON | Select fields, filter or aggregate locally. Preserve business data types. |
| Binary | Return size, checksum and an access-controlled download reference. |
| Multiple machines | Query in parallel with bounded concurrency. Merge per-source ranks; raw BM25 scores from different corpora are not directly comparable. |

Automatic search availability does not require eager indexing. Redact before storage, indexing and delivery. Recheck caller and source access on every read. Distinguish excerpts from complete results. Report truncation, expiry or failed retention explicitly; never rerun the original action to reconstruct output.

Use one validated configuration source per limit, with documented defaults and precedence. Do not silently clamp an explicit setting at another layer. Keep protocol compatibility and resource safeguards explicit. Check actual bytes returned, network traffic and memory with real consumers.

**Verified baseline:** Shell spills locally; the Server content store supports FTS5, BM25 and separate exact reads. Shell spills, child MCP results and task receipts do not all enter that index. The inspected store defaults (64 MiB per source, 256 MiB total, 1,000 sources, 24 hours) describe the baseline, not required constants. Code Mode handles programmable reduction; GrepMesh remains optional for durable distributed search.

## BezHook: standalone publishing and optional sign-in

**Verified baseline:** the bundled CLI forwarded HTTP through a separate local FRP gateway without BezHands. The tunnel token authenticates the publisher to the gateway, not visitors to the site. The CLI has no built-in visitor SSO or management dashboard.

**Proposal:** protect each published site at ingress so a home-hosted app need not implement login. Keep management login, tunnel credentials and visitor access independent. A full embedded identity provider would add an unnecessary dependency for simple deployments.

- Public: explicitly allow anonymous visitors.
- Local: use local credentials without an external identity provider.
- External SSO: accept a compatible OpenID Connect provider and optionally restrict access by group.
- Optional adapters: support BezHands through an explicit identity contract, or an existing cookie-based ingress authorization service through its check endpoint. Neither OAuth resource authorization nor a cookie check alone establishes OIDC support.

For example, publish `home.example.com` to `http://localhost:3000`, select SSO and allow only the Family and Friends groups. If verification fails or the provider is unavailable, keep the protected site closed. Standalone publishing must not require a BezHands account.

## GrepMesh CLI: deferred proposal

Keep the product name GrepMesh. The proposed shorthand is `mg` (Mesh Grep), by analogy with `rg` (ripgrep). Check command collisions and compatibility before adoption. This is not an installed command or a rename decision.
