# Public app binding acceptance

The public_app_binding_run.py runner starts the candidate Node as a front endpoint and two independent candidate Node backends. Two real ShellMCP workers register the same agent-herder ref, each against a different backend /mcp endpoint. Each worker loads its child definition from the standard ShellMCP startup configuration. Native MCP discovery independently identifies each backend, and the routed response must match a direct discovery against that backend.

Before binding, the runner verifies that the same parent-qualified child URL is advertised and reaches the same backend while the child is unique, after a duplicate appears, and after the parent goes offline and returns. Bare legacy aliases remain compatibility routes and are not assumed to be pinned.

The runner applies the binding through the native settings_get/settings_set API with the observed revision and verifies the returned ok acknowledgement plus an independent settings_get readback. It issues an ordinary managed MCP credential through the native QA profile/token/binding APIs. A Python MCP SDK client then uses the same /server/agent-herder/mcp URL throughout.

The runner proves backend A and the qualified backend B route using distinct real backend identities. It stops A while B remains healthy and proves the short URL fails rather than falling through to B. It also disables A and repeats the fail-closed check, restarts the front Node and confirms the stored binding still reaches A, then creates a second isolated frontend and explicitly restores the setting through native CAS. The last case demonstrates settings restoration only; it does not claim automatic cross-owner replication or seamless owner failover.

Run from the repository root with candidate artifacts:

    GOMAXPROCS=2 python3 tests/e2e/node/public_app_binding_run.py /path/to/candidate-node /path/to/shellmcp /path/to/candidate-node --work-root /path/to/task-temp

The work root should be a private disposable directory. The runner takes its .cleanup.lock while active and removes the temporary process roots on completion. It imports the existing topology_fixture.py helper and uses the Python MCP SDK already pinned by the native Node E2E image (mcp==1.28.1; httpx is a transitive dependency).
