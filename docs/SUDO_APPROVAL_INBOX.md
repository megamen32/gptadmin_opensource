# Node shell approval inbox

## Per-Node policy

The inbox is **off by default**, including upgrades. No profile migration,
fleet switch, sudoers change or new permission is involved. Set
`GPTADMIN_APPROVAL_INBOX=1` only in the desired Node's own environment.
It is read on startup. Each Node must have its own config directory and origin.

| Existing decision on this Node | Off | On, even if the inbox is unavailable |
|---|---|---|
| Authorized without approval | Runs normally | Runs normally; no inbox lookup, challenge or push |
| Denied | Denied | Denied |
| Local executor write requiring `ask_before_write` | Existing approval API | Fresh request-specific passkey required; no fallback to ordinary approval |
| Other targets routed through this Hub | Existing policy | Existing policy, including required approvals |

This applies at the Node that **owns the gate and its registered local
executor**. It does not impose a new gate on incoming work from other Hubs.
All local writes already subject to this gate are covered, not just commands
containing the word `sudo`. OS authorization (including macOS sudo/PAM) is
independent. An approval never executes anything by itself. The requester must
resume the task or repeat the exact approved call with its approval ID.

## Reviewing requests

Configure the Node's public HTTPS `PUBLIC_ORIGIN` and admin login, enroll a passkey in
Security, and open `/admin/inbox/` on that origin. Use a secure browser with
WebAuthn JSON conversion support. `localhost` is for isolated tests. Review the
requester, profile, target, tool, exact JSON arguments and deadline. Arguments
can be sensitive: they are available only in the signed-in inbox, rendered as
text, excluded from the ordinary approval JSON and omitted from push. The
queue holds at most 256 records in memory. Opted-in actions above 16 KiB fail
closed. Restart discards the queue and pending ceremonies, not the policy.

Approve or deny a pending request, or revoke an unused approval before the
five-minute deadline. All three require user verification. The one-use random
challenge is associated node-side with the immutable request (including its
argument hash), current state, expiry and choice. The decision rechecks the
record and clock under the consumption lock after verification. Only one
transition wins. Expired and consumed actions cannot be revoked or reused.
Other tabs refresh every two seconds. One active ceremony per browser cookie
jar; starting another replaces the ceremony cookie.

The existing general MFA and security-settings password reauthentication
cookies do not attest to a particular action. There is no request-specific
account password verifier, so no password fallback is offered. Never enter an
OS password here. Platform passkeys, external keys and cross-device QR depend
on the browser and authenticator; the inbox does not force an attachment.

## Notifications

In **Notifications**, select Phone or Mac and Subscribe separately on each
device. Choose Phones only, Macs only, All subscribed or Mute (default) for
this Node. Unsubscribe removes the current endpoint. Subscription and routing
are separate; changing delivery does not enroll any device. Up to 32 endpoints
and a per-Node VAPID key pair live in the private `approval-push` config
subdirectory. Keep it private. Only HTTPS endpoints at `fcm.googleapis.com`,
`web.push.apple.com` and `updates.push.services.mozilla.com` are accepted;
redirects are disabled. Delivery is best effort, with concurrent wake-ups
coalesced. The encrypted payload is the constant `refresh`. The worker ignores
payload contents and opens only the inbox. It has no decision actions.

## Isolated acceptance

From the repository root with Go, Python Playwright and full Chromium:

```sh
go -C go-hub test ./internal/hub -run 'Inbox|Approval|WebAuthn|AskBeforeWrite' -count=1
GPTADMIN_INBOX_E2E=1 go -C go-hub test ./internal/node -run 'TestApprovalInboxBrowsers|TestInboxNodeUpgradeIsolation' -count=1 -v
```

Set `CHROMIUM_BIN` to a full Chromium executable if needed. The headless shell
may deny worker notifications even with test permissions. The browser test
uses two contexts with virtual authenticators, a temporary output marker and
an injected clock. Synthetic subscriptions are removed while muted. The worker
gets a local event; a separate in-memory HTTP sink checks encrypted delivery.
No live push provider, physical phone, Touch ID, QR pairing, hardware key or
privileged command is part of this acceptance.

For the upgrade variant, set `GPTADMIN_INBOX_PREVIOUS_NODE` to an absolute
path to a locally built pre-feature `gptadmin-node`. The test starts two copies
on loopback, upgrades one to the current Node runtime with the inbox enabled,
then upgrades the other with the default settings. It reuses each registry,
identity and profile store, checking real marker writes, denial and mandatory
approvals with no admin login or passkey available. The isolated fixture uses
the same startup-instruction setting for both versions. Without this variable
the same test exercises restarts within the current version. The upgrade run
on 2026-12-13 used the base revision `6f8c868c`; no installer was exercised.
