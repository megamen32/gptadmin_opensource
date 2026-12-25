# Managed child Task to owner Job

Since 1278 a Task of a modern child works without this switch: the executor
offers Tasks itself and any client gets the result or a ready next call, see
[servers for older clients](../MCP_SERVERS_FOR_OLD_CLIENTS.md). This page is
about the older bridge from an upstream Task to a Hub Job.

This is an opt-in poll-only bridge for a managed child registered with
`task_bridge: true`, one owner profile, HTTPS Streamable HTTP, and
`protocol_version: 2026-07-28`. It is disabled by default. Only an authorized
queue callback supplies the existing private Job context; caller metadata
cannot enable Tasks. Discovery must advertise the exact modern version and
the Tasks extension before the first (and only) upstream tool invocation.
The legacy response and receipt lookup use the existing owner-bound Hub Job.
The private upstream identifier is not sent to the legacy client.

Ordinary successful responses remain synchronous; long-running work can
return the ordinary Job receipt at the existing wait deadline. Outside
the bridge the executor follows the Task itself. Invalid or foreign task
states, disconnect from upstream without a known result, and unsupported
interactive inputs fail closed and never resubmit tools/call.

Run the exact local synthetic child and real Node fixture:

```sh
GPTADMIN_OPEN_MCP_TASK_BRIDGE_TEST=1 go -C go-hub test ./internal/node \
  -run '^TestManagedResourceListenRealNode$' -count=1 -timeout 80s
```

The acceptance fixture starts one upstream task, reads the original result
from one authorized Job after closing the original client transport, and
denies foreign receipt reads and task cancellation. The bridge does not
translate interactive task updates or cancel an upstream task on request. The owning Hub rejects both controls rather than reporting local cancellation of a bridged child as child acknowledgement. Status reads retain the original Job, and local deadline expiry is reported as an unknown outcome, not upstream cancellation. Generic Jobs keep their existing controls.
Do not enable it as a fleet default based on this control.

## Abrupt executor restart

With the additional `GPTADMIN_OPEN_MCP_TASK_BRIDGE_RESTART_TEST=1`, the Hub
and the child remain up while a separate ShellMCP process is killed after
upstream polling proves acknowledgement. Recovery of the original Task
through its existing Job is restricted to a stateless registered child with
the identical effective credentials, owner and operation deadline. Executor
checkpoints are sealed using the existing authenticated-encryption facility,
contain no tool arguments, and restore only a read of the original upstream
Task. The owner checks that the Job was dispatched, was not cancelled, and
has the matching child, tool, profile and connection scope. Terminal
executor history is recovered before delivering the terminal receipt.

An old or missing upstream identifier, changed credentials, a session-bound
upstream, dynamic or protected account credentials that cannot be re-proven,
or an expired original deadline are not resumed by substituting identity or
re-running the old command. The first network acknowledgement can be lost
before a checkpoint exists; in that case the upstream outcome remains unknown.
