# Native Windows setup

This is a web installer. Its executable, file version, and build manifest come
from one exact source release. At installation time, the bundled native
bootstrap chooses the newest stable numeric public runtime release and checks
its size and SHA-256 against that release's matrix. An older setup executable
therefore also installs the current stable runtime; its file version identifies
the wizard, not the runtime selected later.

`setup.nsi` packages the reviewed `deploy/install_win.ps1` behind a native NSIS
wizard. It does not implement another service manager, identity store, updater,
or download resolver. A fresh interactive install has **no preselected role**.

The user chooses either to start their own GPT Admin or to connect this computer
to an existing installation. Only the second choice asks for its URL. Existing
role, manager, identity and user/system startup scope are retained. Changing
the role or manager through an update is rejected. Windows performs the normal
UAC elevation prompt; the installer never suppresses or answers it.

The GUI bridge passes inputs as INI data, validates them, and starts the bundled
PowerShell installer using literal process arguments. Public runtime packages
are resolved through the existing release matrix and verified by that installer.
There is no package-URL override in the GUI. Success is shown only after the
native installer exits successfully. A connected-computer result asks the user
to approve the device at their existing center; it does not claim approval.

The program appears in Installed Apps. Its uninstaller uses the existing native
uninstall path, removes its own runtime and startup launchers, and retains
configuration, credentials, identity and data. It does not recursively remove
the installation directory. The setup log does not print generated credentials.

## Build

Install NSIS 3, then run from the repository root:

```sh
python tools/build-windows-installer.py --output build/native/gptadmin-setup.exe
```

The builder works on Windows or Linux. It emits the executable, SHA-256, and a
build manifest containing hashes of all executable installer sources. The
manifest's source hashes also identify a candidate made from a dirty worktree.
No code-signing identity is bundled. Sign the final executable using the
release owner's signing infrastructure when available; the builder does not
remove Windows trust checks.

## Native acceptance

Run only on an elevated, disposable Windows runner with an interactive desktop
and access to the official public GitHub releases:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File tests/e2e/install/windows_gui.ps1 -InstallerPath build/native/gptadmin-setup.exe
```

The test drives the compiled GUI, saves `windows-role-choice.png`, installs the
real published Node and executor into distinct temporary directories, executes
a harmless command through the real Node, confirms executor pending enrollment,
checks identity across an update, and checks native uninstall. It never enrolls
a fixture with a production hub. `finally` cleans up the owned startup tasks.

Advanced automation supports `/S /ROLE=node` or `/S /ROLE=executor
/HUBURL=https://your-center.example`, with `/D=absolute directory` last. A fresh
silent install without `/ROLE` fails. Existing installations can be updated
without repeating their role. Optional `/HUBPORT`, `/PORT`, and `/NAME` allow
isolated acceptance targets and use the native installer's corresponding fields.
`/RESULTFILE=path` optionally saves the existing non-secret UTF-16 result receipt
for automation, including its error message. Its parent directory must exist.

## Acceptance boundaries

Compiling the EXE is not native Windows acceptance. The screenshot and Windows
lifecycle test must pass for the candidate that is published. UAC cancellation
and the publisher's code-signing trust are operating-system concerns; neither is
claimed by the compilation check or bypassed by the test.
