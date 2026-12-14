# Computer Use provider adapter

This standalone adapter prepares [Vercel Labs agent-desktop](https://github.com/vercel-labs/agent-desktop), Apache-2.0, pinned to GitHub release `v1.4.1` and its per-platform SHA-256 digest. Upstream supports macOS 13+, Windows 10 1809+, and Ubuntu 24.04+, on x64 and ARM64. Other operating systems and architectures return `unavailable`. OS version and desktop session requirements are enforced by the provider, not by this adapter.

The provider exposes native application accessibility trees and UI actions through a stdio MCP server. It can operate applications with the authority of the desktop user. Selection, installation and registration neither grant OS permissions nor request them. Do not register it unless explicitly selected.

Build with `go build -o computer-use-adapter .` in this directory. Commands output one JSON object:

* `computer-use-adapter prepare --prefix ABSOLUTE_DIRECTORY`: explicitly download and verify the pinned release, then create the provider executable and its platform helper in that directory. Existing identical files are retained; different files are never replaced. Returns the absolute `command`, `args: ["mcp"]`, and `unavailable` until probed. Prepare again to repair an interrupted install. The prefix must be a private directory controlled by the installing user.
* `computer-use-adapter probe --prefix ABSOLUTE_DIRECTORY`: execute only `agent-desktop status` with a five-second timeout. `ready` means the provider reports accessibility granted and at least one surface available; `permission-required` means accessibility was denied; other errors and unknown states are `unavailable`. A ready result does not promise optional permissions or all capabilities. No dialog or grant is requested.
* Either command accepts `--disabled`, which performs neither installation nor probing and returns `unavailable`.

Each response includes `provider`, `slot`, `version`, `readiness`, and `reason`. After prepare or a probe, register the returned absolute command and arguments as a stdio child using the existing Shell MCP `mcp_manage` mechanism. Discover its tools with `mcp_tools` and invoke them with `mcp_call`; the existing access policy remains authoritative. To uninstall, the owner may remove the two provider files from the dedicated prefix after unregistering the child. This adapter does not remove files.

Run `go test ./...` for the offline public CLI contract. `TEST_RELEASE_DOWNLOAD=1 go test ./...` additionally downloads the official pinned artifact into a temporary directory, prepares twice, and checks its `--version` without opening a desktop. The synthetic status fixture tests readiness without desktop access.
