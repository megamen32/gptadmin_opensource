# GPTAdmin Approval for macOS (prototype v0.1.1)

Rust owns the request, exact argv, execution and receipt. A small AppKit/LocalAuthentication Objective-C bridge draws the dialog and requests a fresh Touch ID authentication. No extra root daemon, no network listener, no NOPASSWD sudoers rules and no password storage.

## Build and install from the GPTAdmin repository

From the repository root, run `cd extras/os/macos/approval && ./install.sh` as the active macOS user (requires Xcode CLT and Rust). No root changes are made by this script. The application is an optional companion and is not included in the unified Node binary.

For a source-only check, run `cargo test --locked --offline` from this directory. The macOS release build uses native AppKit and LocalAuthentication and requires a macOS build host. The biometric test in the menu does not execute a privileged command.

Preview without executing:

```sh
~/.local/bin/gptadmin-approve --preview --reason 'Restart GPTAdmin ShellMCP' -- /bin/launchctl kickstart -k system/com.gptadmin.shellmcp
```

Request from an SSH session belonging to the active console user:

```sh
~/.local/bin/gptadmin-approve --request --reason 'Test administrator access' -- /usr/bin/id -u
```

User mode needs Apple Touch ID for sudo enabled in `/etc/pam.d/sudo_local` (`auth sufficient pam_tid.so`), and may request a second Touch ID because the OS sudo policy grants root separately. No password fallback is submitted: if sudo cannot authenticate, the command fails. No change to sudo PAM is performed automatically.

## Existing root callers (optional protected system install)

Root invocation is intentionally refused from a user-writable app bundle. An administrator may install a reviewed, signed bundle under `/Library/PrivilegedHelperTools/com.bezrabotnyi.gptadmin-approval.app` with root:wheel ownership and no group/world write permissions on every ancestor. Call that bundle's executable with `--request --reason ... -- /absolute/program ...`. This mode presents the GUI in the active console user's session via launchctl asuser and sudo -u, then runs the held argv as root only after the child returns successful approval. This is an application-level approval guard for an already-authorized root caller, not an OS-wide security boundary or a replacement for sudo.

No new command listener or privileged escalation service is installed. Other GPTAdmin root paths are not intercepted. The root-mode prompt can expire or be rejected. Once execution begins, cancellation/timeout is not guaranteed to undo command effects. Indirect scripts can perform additional actions beyond their argv; never pass secrets as command-line arguments. Only the exact argv is displayed, not an audit of every side effect. Production use requires local integration, positive and negative Touch ID tests and review of the trusted installation path.

## Menu bar

Open GPTAdmin Approval.app to keep a shield/lock icon in the macOS menu bar. The menu includes a biometric-only test and Quit. No root action is performed by the test. The status UI is independent of request processes and does not intercept other GPTAdmin root operations. This release adds no login item automatically.
