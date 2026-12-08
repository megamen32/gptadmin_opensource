# Private service exposure ingress

Exposure hostnames have the form `<port>-<node>-<12-character id>.t.became.bezrabotnyi.com`. They must reach the same active Hub ingress as the canonical public API **with the original Host and query**. They are distinct from child MCP hosts and the standalone exposure staging host.

Regression: routing these names through the broad child wildcard sent users to the legacy Hub, where a root request redirected to `/admin/` instead of `/admin/expose-auth?id=...&next=...`. The Nginx wildcard also retained an obsolete staging upstream. Only the exact exposure host pattern should use the existing active-Hub upstream; the staging hostname and other children remain unchanged.

## Offline candidate and installation

`scripts/gptadmin_exposure_ingress.py` takes the reviewed existing configuration and writes a new candidate (exclusive creation). It rejects missing or ambiguous anchors and is idempotent:

```sh
python3 scripts/gptadmin_exposure_ingress.py nginx reviewed-nginx.conf candidate-nginx.conf
python3 scripts/gptadmin_exposure_ingress.py haos reviewed-haproxy.cfg candidate-haproxy.cfg
```

Install via the existing Nginx configuration validation and graceful reload; preserve a hash-verified before-image. Install HAOS through `scripts/gptadmin_haos_ingress_swap.sh` with expected live and candidate SHA-256, after validating against the same router-users configuration. No DNS, credential, grants, or Hub binary change is required. Do not redirect arbitrary child or physical-node hostnames into this rule.

## Acceptance

```sh
python3 -m pytest -q tests/test_exposure_ingress.py
(cd go-hub && go test ./internal/hub -run '^TestExpose' -count=1)
python3 tests/e2e/expose_service_ingress.py --url 'https://<issued-exposure-host>/?utm_source=chatgpt.com' --hub https://mcp.bezrabotnyi.com
```

The live smoke checks the actual private exposure redirect, original path/query, Hub login continuation, and unknown-ID rejection. The Go fixture exercises password submission, signed admin cookie, one-time exposure code, the exposure-scoped cookie, proxy delivery, credential isolation and revoke. For live acceptance, open the real URL in a fresh browser session, authenticate using the ordinary Hub login, and confirm the original service opens without landing in the admin UI. Repeat with the exposure cookie and without a cookie.
