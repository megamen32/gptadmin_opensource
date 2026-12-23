# BezHands

[Русский](README.ru.md) · [简体中文](README.zh.md) · [Documentation](docs/Home.md) · [Ecosystem](docs/ECOSYSTEM.md)

Run a command on an approved machine from your AI client. BezHands Server checks access and routes the request to BezHands Client. Full combines Server and Client. Client here means the installed executor, not the AI's MCP client.

![AI client connects through BezHands Server to a Client on an approved machine](docs/assets/client-hub-machine.svg)

## Self-hosting and trust

BezHands is designed for self-hosting. The Server is operated by the installation owner, and the project's hosted FRP tunnel is an optional convenience for users who do not already have suitable connectivity. A separately managed domain is a documented alternative. Providing transport must not confer administrative or executor permissions.

Review the [public release artifacts](https://github.com/megamen32/gptadmin_opensource/releases) and [security model](docs/SECURITY_DOCS.md) independently. Self-hosting does not imply that every optional integration or download channel is independent of third-party services. The complete runtime dependency and trust claims require release-specific verification.

## Install Bez Hands Full

For Intel and Apple Silicon, download the [macOS DMG](https://became.bezrabotnyi.com/download/macos/bezhands-macos.dmg) and verify its [SHA-256](https://became.bezrabotnyi.com/download/macos/bezhands-macos.dmg.sha256). The ad hoc build has no Developer ID or Apple notarization. If macOS cannot identify the developer, open the trusted app once, then select **System Settings → Privacy & Security → Open Anyway**.

On the [landing page](https://became.bezrabotnyi.com/), select your OS. Download the [Windows installer](https://became.bezrabotnyi.com/download/windows/bezhands-setup.exe) ([SHA-256](https://became.bezrabotnyi.com/download/windows/bezhands-setup.exe.sha256)) or the [Linux/macOS setup script](https://became.bezrabotnyi.com/install.sh). The Unix download is a Bash script, not a graphical installer. Alternatively, copy the command for your terminal:

```bash
# 1. Install (Linux / macOS — auto-detects user/system mode)
curl -s https://became.bezrabotnyi.com/install.sh | bash
```

```powershell
# Windows (PowerShell, no Administrator needed)
iwr -UseBasicParsing https://became.bezrabotnyi.com/install_win.ps1 | iex
```

On Unix, a fresh install opens interactive setup for Full; rerunning the script updates an existing installation. For an executor-only machine,
use the explicit [Client install](docs/SHELLMCP.md#install-a-managed-executor).
If the landing host is unavailable, use the GitHub scripts for [Linux/macOS](https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install.sh) or [Windows](https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/deploy/install_win.ps1). Both select the highest complete stable release and check the package SHA-256 before installation.

## Try a read-only command

1. Finish setup and note your Server’s public HTTPS URL.
2. Connect Claude or a supported ChatGPT MCP client to the URL ending in `/mcp`, sign in and review the tools. For a Custom GPT Action, import `/actions/openapi.yaml` instead.
3. Check the device fingerprint before approving it. Ask the client to run `pwd` on that Unix machine. Check that the result shows the working directory.

[Getting started](docs/GETTING_STARTED.md) · [Client adapters](docs/ADAPTERS.md) · [Security](docs/SECURITY_DOCS.md)

## What happens during an outage?

New installations default to [Ordered Mesh](docs/ORDERED_MESH.md). Each node observes a signed candidate list and selects a coordinator by priority and node ID. This is not majority consensus: a network partition can leave each side with a writer. The optional guarded ingress has its own admission checks.

Alternatively, an installation can explicitly use [Raft quorum](docs/QUORUM_FAILOVER.md): in a three-voter configuration any two voters can elect a leader. [Standby recovery](docs/FAILOVER.md) is a separate mode. Task output normally remains on its accepting Server and can be unavailable while that owner is offline.

An existing legacy compatibility token remains valid until its owner explicitly rotates or removes it.

### Memory: measured container baseline

This is a **Linux container**, not a VPS measurement. On 2026-12-13 we built
Server, standalone Client and Full from source commit
`6f8c868c0a6eb151d1e20f84d3d71deb446cbd00` (`VERSION` 1246), using Go 1.26.4
on linux/amd64. These are source builds, not the published release binaries:
their embedded Server version is `go-dev`, and standalone Client reports `3`.
Published v1246 points to source `0269a245dd135c2debe2bb812ac1b2b80fa51b90`;
between that source and the measured commit, changes under the two Go modules
are tests only. A deployment may run different binaries or configuration.

Each component ran alone in a fresh Docker cgroup with one CPU, 1 GiB memory,
no swap and no network outside the container. After MCP initialization, idle
was sampled for five seconds, followed by 60 seconds of sequential, validated
real MCP calls. Server and Full executed a sandboxed JavaScript marker; Client
executed `printf benchmark_ok`. Load therefore differs across components and
does not model remote traffic or large results. The sampler reads `/proc` every
100 ms; peaks below are observed samples, not guaranteed true maxima. RSS can
double-count shared pages. MB below is decimal; 1 MiB = 1,048,576 bytes.

| Component | Startup process peak | Idle process peak | Loaded process peak | Loaded children peak | Loaded combined tree peak | Successful calls / errors |
|---|---:|---:|---:|---:|---:|---:|
| Server | 20,308,992 B (20.3 MB) | 23,629,824 B (23.6 MB) | 102,137,856 B (102.1 MB) | 0 B | 102,137,856 B (102.1 MB) | 2,469 / 0 |
| Client | 3,121,152 B (3.1 MB) | 12,992,512 B (13.0 MB) | 19,259,392 B (19.3 MB) | 3,391,488 B (3.4 MB) | 22,548,480 B (22.5 MB) | 250 / 0 |
| Full | 27,930,624 B (27.9 MB) | 31,993,856 B (32.0 MB) | 100,696,064 B (100.7 MB) | 0 B | 100,696,064 B (100.7 MB) | 2,527 / 0 |

Startup had 5/1/13 samples, idle 50/49/50, load 593/594/592 respectively;
especially the Client startup value is only one sample. Child and process
peaks can occur at different times: the tree peak is the maximum sum in the
same sample. No container reported an OOM event. Cgroup memory peak includes
the sampler and cache, and is not process RSS (Server/Client/Full respectively
98,054,144 / 22,016,000 / 86,200,320 bytes). Kernel RSS and cgroup accounting
use different accounting and sampling, so these numbers need not order alike.
Under this workload the blanket claims “Server under 30 MB” and “Full around
60 MB” do not describe the loaded peaks; they might describe other workloads.
This does not invalidate historical measurements on different VPSs.

Reproduce on Linux with Docker, Go, and a private empty output directory:
`bash scripts/run_memory_benchmark.sh /absolute/path/to/output 60`.
The runner builds with at most two Go compiler workers, then executes the
components sequentially in isolated containers. The default image is
`node:22-bookworm` (Python is only the benchmark driver, not the measured
Full); set `BENCH_IMAGE` to another image containing Python 3 and `/bin/sh`.
The results above used local image
`sha256:c94ae5a0388dcee5864a17df9141ee722ce4f1c89fa5cdef7ffc39a2caf326c6`.
The runner records image identity, compiler, source commit, binary hashes and
JSON results. It uses disposable local-only credentials and exits nonzero on
failed calls. Do not run this as a production load test.
