"""Generate disposable joined-QA overlays without changing product source."""
import json
from pathlib import Path
import sys


def substitute(src, old, new):
    if src.count(old) != 1:
        raise ValueError(f"joined QA prerequisite marker unavailable: {old!r}")
    return src.replace(old, new)


repo, fixture, stage = map(Path, sys.argv[1:])
hub = repo / 'go-hub/internal/hub'
shell = repo / 'go-shellmcp'
native = fixture.parent
server = (hub / 'server.go').read_text()
server = substitute(server, 'sequenceAdmissionBindings *sequenceAdmissionSnapshot',
                    'sequenceAdmissionBindings *sequenceAdmissionSnapshot\n privateOriginalHarness *privateOriginalAdmissionHarness')
server = substitute(server, '\t\tif _, present := meta["com.gptadmin/sealedLocalOriginalV1"]; present {', '''
        if candidate, present := meta["com.gptadmin/sealedLocalOriginalV1"]; present {
            if id, handled := s.admitPrivateOriginalFixture(r, agent, name, args, candidate); handled {
                return mcpToolResult(map[string]any{"status":"fixture_sealed_local","request_id":id,"executed":false}), nil, false
            }'''.lstrip('\n'))
(stage / 'server.go.in').write_text(server)

queue = substitute((hub / 'local_shell_handoff.go').read_text(),
                   '\topaque := len(job.originalCommand) != 0',
                   '''    if strings.HasPrefix(job.RequestKey, "v06-local-original:") {
        return nil, errDurableAcceptanceCapability
    }
\topaque := len(job.originalCommand) != 0''')
(stage / 'queue.go.in').write_text(queue)

runtime = shell / 'runtime/v06_rehearsal.go'
rt = runtime.read_text()
if 'type V06RehearsalConsumer =' not in rt:
    rt = substitute(rt, 'type V06RehearsalTool = server.V06RehearsalTool',
                    'type V06RehearsalTool = server.V06RehearsalTool\n'
                    'type V06RehearsalConsumer = server.V06RehearsalConsumer')
(stage / 'runtime.go.in').write_text(rt)
overlay = {
    hub / 'server.go': stage / 'server.go.in',
    hub / 'local_shell_handoff.go': stage / 'queue.go.in',
    hub / 'private_original_harness_join_qa.go': fixture / 'admission.go.in',
    hub / 'private_original_harness_custody_test.go': fixture / 'custody.go.in',
    hub / 'private_original_harness_native_test.go': fixture / 'native.go.in',
    runtime: stage / 'runtime.go.in',
    shell / 'internal/server/v06_rehearsal_offer_join_qa.go': fixture / 'rehearsal-verifier.go.in',
    shell / 'internal/server/v06_native_consumer_qa_linux.go': native / 'handoff/consumer_linux.go.in',
    shell / 'internal/authority/v06_native_rights_join_qa.go': native / 'handoff/authority.go.in',
}
if any(not source.is_file() for source in overlay.values()):
    raise ValueError('joined QA fixture or pinned consumer template missing')
(stage / 'overlay.json').write_text(json.dumps({'Replace': {str(k): str(v) for k, v in overlay.items()}}))
