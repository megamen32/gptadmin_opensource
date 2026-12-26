# Signed connection rights

The leading node signs one decision per connection. Other nodes and executors
check that decision themselves, so an ordinary command needs no request to the
leader. This page covers ordinary queued commands. Client-signed original
commands (`original_command_v1`) keep their own signed rights.

## How a command is admitted

1. The leader signs a record for every live connection: a digest of the
   connection identity, the machines it may use, a version and an end time.
   The signing key is derived from `OAUTH_CLIENT_SECRET`, which every node that
   can lead already has. No new secret is created.
2. Every enrolled node fetches the signed set after its heartbeat, normally
   every 30 seconds, and saves it in `connection_rights.json` (mode `0600`).
   The set contains digests and no credentials.
3. New OAuth access tokens carry the issuer's signature in the token header. A
   node checks the token, the client registration and the signed decision
   locally. It asks the leader only when it cannot decide: a token issued before
   the update, a connection it has not heard of, an expired decision, or an
   access state older than the decisions.
4. The Hub puts the caller's decision into the queue offer. The executor verifies
   it immediately before it records the start of the command.

The Hub still decides which tool, folder and action are allowed. The executor
checks that the connection is live, not expired and allowed on this machine.
It relies on its Hub to name the calling connection correctly.

## How long revoked access can still work

| Situation | Longest delay |
|---|---|
| Node and executor are connected | about one minute: one heartbeat, then the next poll |
| Node is cut off from the leader, OAuth client (ChatGPT, Claude) | `revoked_access_max_hours`, but never longer than the access token, 12 hours |
| Node is cut off from the leader, permanent token, executor that checks | `revoked_access_max_hours`, 24 hours by default |
| Node is cut off from the leader, permanent token, executor that does not check | until the connection to a leader returns, as before |

A command that has already started is not stopped. When no node can lead for the
whole lifetime, decisions expire and commands are refused until a leader returns.

A revocation has to reach one more node before the leader is lost. If the leader
dies within that heartbeat, the next leader does not know of it, and access stays
until the former leader returns or the connection is revoked again.

An executor remembers a revocation across restarts. An older grant from a Hub
that missed the revocation does not restore access.

A crash or a full disk while an executor saves a decision does not lock it. It
continues from the last complete file. If the file itself is damaged, it starts
empty and logs `saved access decisions are damaged`; the Hub sends current
decisions with the next commands.

## Settings

| Setting | Where | Default | Purpose |
|---|---|---|---|
| `revoked_access_max_hours` | Hub settings, on every Hub that can lead | `24` | Longest time a cut off node can accept a connection revoked meanwhile, 1 to 720 hours. Decisions are signed for this long and renewed about hourly, sooner for short values. No restart is needed. |
| `SHELLMCP_CONNECTION_RIGHTS_KEY` | environment of a separate executor (`shellmcp`) | empty | Public key of the leading nodes. Empty keeps the previous admission. An unusable value refuses queued commands. A node does not use it. |

A shorter time takes effect as earlier decisions run out. It also shortens the
time that allowed commands keep working when no node can lead.

`GET /healthz` returns `connection_rights` with the public `key`, its short
`key_id`, the number of records and whether this node signs them.

## Which executors check

**The executor of a node** needs no setting. It runs in one process with its Hub
and takes the key that this Hub accepted from its enrolled leader. The check
starts with the first signed set and stays on across restarts. Until then, for
example beside a leader older than 1277 or without `OAUTH_CLIENT_SECRET`, the Hub
asks the leader as before. The log says
`signed connection rights required for queued commands key_id=…`. On Windows a
node's executor does not check, because its files have no owner-only mode.

**A separate executor** reaches its Hub over the network and does not take a key
from it. Set `SHELLMCP_CONNECTION_RIGHTS_KEY` to `connection_rights.key` from
`/healthz` and restart it. Every Hub that queues its commands must be 1277 or
newer. An older one sends no decisions, and the executor refuses its commands
with `access_rights_missing`. To go back, remove the variable and restart.

## Changing OAUTH_CLIENT_SECRET

The signing key is derived from this secret, so it changes too. Nodes follow by
themselves: replace the secret on one node after the other and restart each.
Permanent tokens keep working. OAuth clients sign in again, because their tokens
were signed with the former secret.

- A node with the former secret takes the new key from its leader's next set.
- An executor accepts the replaced key for two more minutes, for commands that
  were already queued. A decision that refuses this machine, known under
  either key, applies to both.
- A set with another key and an older access state is ignored, so a leader that
  was cut off with the former secret cannot bring old access back.
- A separate executor with a pinned key needs the new value at the same moment.

## Refusals

Every refusal says `executed: false`.

| Code | Meaning |
|---|---|
| `access_revoked` | The connection was revoked. |
| `access_rights_expired` | No leader has renewed the decision in time. |
| `access_machine_denied` | The connection has no access to this machine. |
| `access_rights_missing` | The Hub sent no decision, usually because it is older. |
| `access_rights_invalid` | The decision does not match the trusted key. |
| `access_rights_unavailable` | The executor cannot read or save decisions, or its key is unusable. |

## Limits

- A profile can name up to 64 machines. With more, connections of that profile
  reach no machine through an executor that checks decisions, and the leader
  logs the reason. Allow every machine or split the profile.
- A target that does not name a machine, such as a virtual MCP, does not narrow
  the machine list. The Hub still checks that target.
- A heartbeat reply names the 32 newest revocations. Others arrive with the
  commands they concern. They never travel with other commands, so revoking many
  connections at once does not shrink the room for a command. A Hub of 1277
  sends them with every command: an executor that accepts 16 KB per command
  then refuses all but short ones until the revocations end.
- An executor remembers up to 128 connections with unexpired decisions. When
  the memory is full, a new connection takes the place of the grant that ends
  first. A decision that refuses this machine keeps its place.
  Announced revocations of connections that never worked on this machine take
  at most half of that room. Such a connection still brings its own newest
  decision with its first command.
- Direct `POST /exec` calls do not use the queue and keep their own admission.
- The executor check needs a system with POSIX file permissions. A separate
  executor on Windows must not set the key.
- Saved secrets are a separate matter. A node uses its own secret store first
  and asks the leader for the rest, so while the leader is down a command whose
  secret is saved only on the leader fails with "secret not found".
- While the network is split, two nodes can lead at once. Each side then follows
  the decisions of its own leader until the network is whole.

## Check on a two-node stand

`ordered_mesh.py --member-recovery --ws-recovery --connection-rights` starts two
real nodes, replaces `OAUTH_CLIENT_SECRET` on both under a stream of commands,
revokes two connections and kills the leader. Add `--upgrade-from OLD_NODE` to start from an older version. The other
requirements are the same as in [Expose service](./EXPOSE_SERVICE.md).
