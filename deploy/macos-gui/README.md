# Native macOS installer

`GPT Admin.app` is a Swift/AppKit installer in a DMG. A fresh install requires an
explicit choice between creating a GPT Admin centre (`node`) and connecting this
Mac to an existing centre (`executor`). The latter requires its HTTP(S) URL. A
recognised user installation keeps its role and connection identity on update.
Existing system, managed, and unknown legacy installations are left to their
normal update path.

The app invokes the reviewed `deploy/install.sh` with an argument array and an
explicit environment for a fresh installation. Updates execute the saved,
installed CLI directly, so opening an older DMG cannot replace a newer CLI with
its bundled copy. The existing CLI retains responsibility for release digest
verification, configuration, registration, and launchd services. No terminal,
Xcode, or preinstalled Python is required on the user's Mac. Installation is per
user and services run after that user signs in.

## Runtime and updates

The universal GUI selects the native arm64 or x86_64 CPython runtime. Both are
pinned to the official Astral python-build-standalone assets in
`python-runtime.json`, including byte counts and SHA256 hashes. The builder
verifies each complete archive before extracting it and retains its bundled
license files.

The native runtime is copied to
`~/Library/Application Support/GPTAdmin/InstallerRuntime/<release>/<arch>/python`.
The CLI is stored at `~/.local/share/gptadmin/cli/gptadmin.py`; a permanent
`~/.local/bin/gptadmin` launcher uses that interpreter and retains the exact
configuration and CLI paths. macOS automatic-update wrappers use the same
interpreter and quote all paths. Ejecting the DMG does not remove the installed
runtime.

## Candidate build and verification

Build on a Mac with Xcode tools and Python 3 available:

```sh
python3 tools/build-macos-installer.py --output /absolute/path/to/output --cache /absolute/path/to/cache
bash tests/e2e/install/macos_gui_smoke.sh '/absolute/path/to/output/GPT Admin.app' /absolute/path/to/qa
```

The output contains a universal app, `GPTAdmin-macOS-candidate.dmg`, its SHA256,
and `build-result.json`. Candidate code is ad-hoc signed for structural
verification. It is not a public installer approved by Gatekeeper.

The smoke tests execute the real embedded interpreter and packaged CLI with a
minimal PATH, including relocated paths containing spaces, apostrophes, and
dollar signs. Native AppKit diagnostics render the unselected, node, and executor
views and verify the form states. Diagnostics do not perform an installation or
load launchd jobs. An actual fresh-Mac installation and update still need release
acceptance on a disposable machine.

## Public release gate

Build public artifacts from the project's sanitized public source. The builder
copies its local CLI into the app; private checkout defaults must not be shipped.
Release packaging requires both a Developer ID Application identity and a
notarytool keychain profile:

```sh
python3 tools/build-macos-installer.py --release --signing-identity 'Developer ID Application: ...' --notary-profile gptadmin-release --output /absolute/path/to/release
```

The builder signs nested code and the app, submits the DMG to Apple, requires an
Accepted result, staples the ticket, and validates it before reporting
`release_ready: true`. It does not change quarantine attributes, disable
Gatekeeper, request Accessibility or Screen Recording, or bypass system prompts.
Without Developer ID and notarization the candidate must not be advertised as a
normal consumer Mac download.

CI can pass `--keychain /path/to/temporary.keychain-db` to isolate both signing
and notarization credentials. It does not need to change the login keychain,
default keychain, or keychain search list. The CI release version and build number
are passed using `--version` and `--build`; use numeric Apple bundle versions
(for example `--version 1180.0.0 --build 1180` for release `v1180`).

Primary references:

- https://github.com/astral-sh/python-build-standalone/releases/tag/20261124
- https://developer.apple.com/documentation/security/notarizing-macos-software-before-distribution
- https://developer.apple.com/documentation/security/packaging-mac-software-for-distribution
