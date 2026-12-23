# Native desktop installers and release automation

## User choices

A fresh graphical installer asks for one of two goals before installation:

- Full: install Server and Client together and open the administration UI.
- Client: connect this computer to an existing Server.

The wizard does not preselect an unknown role or an operator's private Hub.
An update retains the existing role, scope, center URL and device identity.
A fresh executor explains enrollment approval. An update explains that the
existing connection settings were retained, without asking for approval again.

## Optional status indicator

The session helper is separate from Full and Client. Hiding it leaves
the service running. It reads a non-secret installation receipt, checks the
Hub's `/healthz` and, for executors, checks the installed executable. “Hub
reachable” does not assert that a device has been approved. The setting is
per user. A second launch reuses the active indicator.

- Windows: the fresh interactive wizard checks **Показывать значок** by default.
  Use **Показать значок** or **Скрыть значок** in the Bez Hands Start Menu
  folder at any time. Silent setup does not opt a new user in. Installed Apps
  removes the helper and shortcuts while preserving settings.
- macOS: select the menu bar checkbox in the graphical installer. To restore
  the icon after hiding it, run `gptadmin --user indicator show`.
- Linux: per-user interactive setup offers the indicator in a desktop session.
  Use `gptadmin --user indicator show`, `hide` or `status`. A StatusNotifier
  host displays the icon; without one, `notify-send` reports changes through
  the desktop notification service. System installs require no GUI packages.
- Android: use Termux and Termux:API from compatible sources, install the
  `termux-api` package and grant notification permission. Use `gptadmin-status
  show`, `gptadmin-status hide` or `gptadmin-status status`. The optional
  notification uses its own ID. Android and Termux own the foreground-service
  notification. Neither tested app provides a custom Quick Settings tile.

## Delivery formats

| Platform | Installer | Runtime setup |
| --- | --- | --- |
| Windows | `bezhands-setup.exe`, native NSIS wizard | Reviewed PowerShell bootstrap |
| macOS | `bezhands-macos.dmg`, universal native application | Reviewed CLI and bundled Python |
| Linux | Existing terminal bootstrap | Existing installation lifecycle |

The Windows executable is a web installer. Its file version and build manifest
identify the source release that built the wizard. At installation time the
existing resolver selects the latest stable numeric runtime release and verifies
its release matrix, size and SHA256. Opening an archived installer therefore
installs the current stable runtime. The GUI does not expose a PackageUrl bypass.

Before publication, Windows x64 CI runs the same executable with `/OFFLINE` and
the Full and Client ZIPs from the same build. The installer checks each ZIP
against the size and SHA-256 embedded at packaging time. Normal launches keep
using the public release resolver.

The macOS application carries pinned Python runtimes for Intel and Apple Silicon.
It retains the interpreter and CLI in the user's installation so updates and the
permanent launcher continue working after the DMG is unmounted. Reopening an older
application updates through the already installed CLI, preserving that CLI until
the normal updater replaces it.

## Automatic public release

Every new numeric VERSION starting at 1181 uses this path:

1. The canonical sanitized public source enters Public Product CI.
2. Public Product CI calls the reusable native-installers workflow. It builds and
   exercises the real Windows wizard and the universal macOS application.
3. The required product gate waits for these jobs together with the existing
   runtime, package and lifecycle jobs.
4. The publisher downloads immutable artifacts from that exact source commit,
   CI run and attempt. It checks source, VERSION, platform, bytes and hashes.
5. The full vN release includes the verified native installers and
   `desktop-installers.json` along with the existing runtime release assets.

The publisher does not build or substitute a local installer. The native payload
is the output accepted by CI. A failed native job prevents that release.
The runtime release matrix retains its existing sixteen runtime archives.
Desktop artifacts have a separate versioned manifest.

Required artifact names:

- `native-windows-{40-character source SHA}-attempt-{attempt}`
- `native-macos-{40-character source SHA}-attempt-{attempt}`

Windows payload: `bezhands-setup.exe`, its `.sha256`, and its `.build.json`.
The file version is `1.0.VERSION.0`.

macOS payload: one DMG, its `.sha256`, and `build-result.json`.
The application version is `1.0.VERSION`. A signed release has
`release_ready=true`, Developer ID signing, accepted notarization and stapling.

The public publisher preserves reconciliation of historical releases through
1180. New releases require the desktop manifest and both native CI artifacts.

## Apple signing configuration

The reusable workflow signs only a trusted push to public main. Pull requests
and focused QA branches build candidates without accessing signing credentials.

Configure these Actions secrets in the public mirror:

| Secret | Value |
| --- | --- |
| MACOS_CERTIFICATE_P12_BASE64 | Base64 export of the Developer ID Application certificate and private key |
| MACOS_CERTIFICATE_PASSWORD | Password protecting that P12 export |
| MACOS_SIGNING_IDENTITY | Full `Developer ID Application: ...` identity |
| APPLE_ID | Apple account used for notarization |
| APPLE_TEAM_ID | Developer team ID |
| APPLE_NOTARY_PASSWORD | Apple app-specific password for notarization |

CI imports the certificate into a dedicated temporary keychain, grants codesign
access to that keychain, validates a notarytool profile there, and deletes the
keychain afterward. It does not replace the default keychain or its search list.
Credentials are not stored in the repository or build artifacts.

When no signing credentials are configured, CI builds and verifies
`bezhands-macos.dmg`. Starting with v1275, the publisher ships the verified DMG
and its SHA-256 file with status `ad-hoc`. It has no Developer ID or notarization.
After checking the digest, open the trusted app. If macOS cannot identify the
developer, use System Settings → Privacy & Security → Open Anyway.
An incomplete signing configuration or a failed
signing/notarization operation fails the macOS job.

Once the six secrets are configured, subsequent version releases sign, notarize,
staple and publish the DMG automatically. No manual build or asset upload is needed.

## Local build and acceptance

Windows, with NSIS installed:

```sh
python tools/build-windows-installer.py --output build/native/bezhands-setup.exe --version 1.0.1181.0
```

On an elevated disposable Windows runner:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File tests/e2e/install/windows_gui.ps1 -InstallerPath C:\\path\\bezhands-setup.exe
```

The acceptance drives the real choice screen, installs Full and Client into
isolated directories, executes a harmless command, checks pending enrollment,
retains identity across an update, and removes each installation's owned startup
and program files while retaining settings.

On a Mac with the command-line build tools, a candidate can be built and exercised:

```sh
python3 tools/build-macos-installer.py --output /tmp/gptadmin-macos
bash tests/e2e/install/macos_gui_smoke.sh "/tmp/gptadmin-macos/Bez Hands.app" /tmp/gptadmin-macos/qa
```

The smoke checks both architecture slices and exercises the native AppKit view, the bundled
interpreter, a relocated permanent launcher, and the existing CLI update path.
It does not install services on the Mac used to validate the candidate.

A production Mac build adds `--release`, `--signing-identity`,
`--notary-profile`, and optionally `--keychain`. The builder fails without
the release prerequisites and never removes quarantine or disables Gatekeeper.
