---
name: recover-privileges
description: Recover an authorized macOS GPTAdmin root step through the local Touch ID approval companion.
---

# Recover macOS privileges

The macOS approval companion is an optional application. Rust owns the request,
exact argv, execution and receipt. It uses a small AppKit and LocalAuthentication
bridge for a fresh Touch ID decision. It does not add a root daemon, network
listener, NOPASSWD sudoers rule or password storage.

Install it as the active macOS user from the repository root with
`cd extras/os/macos/approval && ./install.sh`. The install script requires Xcode
Command Line Tools and Rust and makes no root changes.

Preview an exact command without executing it:

```sh
~/.local/bin/gptadmin-approve --preview --reason 'Restart GPTAdmin ShellMCP' -- /bin/launchctl kickstart -k system/com.gptadmin.shellmcp
```

Request an authorized root step from an SSH session belonging to the active
console user:

```sh
~/.local/bin/gptadmin-approve --request --reason 'Test administrator access' -- /usr/bin/id -u
```

The user-mode path depends on Touch ID being enabled for sudo in
`/etc/pam.d/sudo_local` with `auth sufficient pam_tid.so`. The command fails if
sudo cannot authenticate. The companion does not change sudo PAM automatically.

Root invocation requires a reviewed, signed bundle under
`/Library/PrivilegedHelperTools/com.bezrabotnyi.gptadmin-approval.app` with
root:wheel ownership and no group or world write permissions on its ancestors.
It presents the GUI in the active console user's session and runs the held argv
as root only after approval. This is an application-level guard for an already
authorized root caller and does not replace sudo.

Never pass secrets as command-line arguments. Approval can expire or be rejected,
and cancellation after execution begins is not guaranteed to undo effects.
