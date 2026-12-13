# OAuth owner delegation: isolated acceptance status

## Black-box RED

Against a freshly built Hub and executor including upstream `31bc7f4e`, run:

```
CHROME_BIN=/usr/bin/google-chrome python tests/e2e/node/oauth_onboarding_run.py <node> <shell> --owner-boundary-red
```

The synthetic owner signs in, selects a full profile, and attempts to explicitly
confirm owner-role delegation. The existing screen has no
`#rights_delegate_owner` confirmation; the browser test fails before any grant.
An earlier isolated probe without that confirmation reached the issued client
and received HTTP 403 for profile administration. This endpoint also allows
admins, so the positive case additionally changes an owner-only binding and
checks the resulting inventory from an independent fixture credential.

## GREEN

The same command passed after implementation on the local candidate based on
`7cb49348`. In Chromium at 390 and 1200 px the single summary describes owner
authority only after confirmation. A child issued with explicit owner role
created a profile, bound a different connection to it, changed a privileged
role and revoked that credential. Under the same consent an ordinary full
client received 403. Changing the approved revision denied further issuance
(403) and invalidated the owner child (401).

`--owner-reconnect` separately selects the built-in full owner option without
a saved owner profile. Omitting confirmation returns 403. Switching to keep
initially left a required checkbox active (RED); it now disables and clears it.
After confirmation, the new child called `access_profiles` through MCP;
revoking the manager then denied the child (401).

Use the same command with `--permissions-only`, `--full-delegation-only`,
`--issuance-only` and no flag for restricted reconnect, ordinary full clients,
HTTP/MCP issuance and the original full gate including forged consent, PKCE,
executor permissions, reload and revocation. These passed on `58070ca5`.
From `go-hub`, the additional regression command was:

```
go test ./internal/hub -run '^Test(OAuth|BrowserGrepMesh|AccessAdmin|ManagedMCP|CodeModeReuse)' -count=1 -timeout 180s
```

## First owner connection baseline

The same isolated fixture, invoked with `--first-owner-bootstrap`, passed on
the pre-change candidate with upstream `31bc7f4e`: the administrator signs in,
explicitly selects `owner-full`, and that first connection calls the Hub MCP
`access_profiles` list successfully. No preexisting MCP connection or stored
owner profile is created by the fixture. This is a passing baseline, not a RED.
The final bootstrap scenario also skips executor setup and approval, so no
prior fixture control-plane MCP call is needed. All operations use isolated
temporary state, loopback processes and synthetic credentials.

## Read-only approval ceiling

On `58070ca5`, an additional external assertion failed: a wildcard profile
with full mode but `read_only` approval displayed the owner checkbox. The
updated scenario also posts a forged confirmation for this profile and
requires the server to reject it independently of the browser control.
Both assertions passed with the `cdb424c0` fix, including HTTP 403 for the
forged confirmation. All seven browser runs above passed again, as did the
Go regression command (16.355 s). The candidate excludes an unrelated
whitespace-only reformat of the retry settings from the build tree. No live
grants, production changes or publication were part of this acceptance.
