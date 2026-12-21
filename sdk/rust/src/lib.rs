use serde::{de::DeserializeOwned, Deserialize};
use std::io::{self, BufRead, BufReader, Read, Write};
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Child, ChildStdin, ChildStdout, Command, Stdio};
use std::sync::Arc;
use tempfile::TempDir;

mod storage;

pub type Words = [String; 3];

// Control events contain a 2048-byte ticket at most, plus its decoded request.
const EVENT_LIMIT: u64 = 16 * 1024;

/// Requested access only. Pairing does not grant rights.
#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct PairOffer {
    pub tools: Vec<String>,
    pub read_roots: Vec<String>,
    pub write_roots: Vec<String>,
}

impl PairOffer {
    fn append(&self, cmd: &mut Command) {
        for (flag, values) in [
            ("--tool", &self.tools),
            ("--read-root", &self.read_roots),
            ("--write-root", &self.write_roots),
        ] {
            for value in values {
                cmd.arg(flag).arg(value);
            }
        }
    }
}

/// Paths only. The node loads and validates the keys on the local machine.
#[derive(Clone, Copy)]
pub struct DirectKeys<'a> {
    pub private_key_file: &'a Path,
    pub peer_public_key_file: &'a Path,
}

impl DirectKeys<'_> {
    fn append(self, cmd: &mut Command) -> io::Result<()> {
        for (flag, path) in [
            ("--private-key-file", self.private_key_file),
            ("--peer-public-key-file", self.peer_public_key_file),
        ] {
            let clean = path
                .to_str()
                .and_then(|s| s.strip_prefix('/'))
                .is_some_and(|s| {
                    !s.contains('\0') && s.split('/').all(|part| !matches!(part, "" | "." | ".."))
                });
            if !clean {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidInput,
                    "expected absolute UTF-8 key paths",
                ));
            }
            cmd.arg(flag).arg(path);
        }
        Ok(())
    }
}

#[derive(Deserialize, Debug)]
pub struct DirectReceipt {
    pub command: String,
    pub ok: bool,
    pub action: String,
    pub service: String,
    pub peer: String,
}

#[derive(Deserialize)]
pub struct Invitation {
    pub invitation: String,
    pub target: String,
    pub expires_ms: i64,
}

#[derive(Deserialize)]
struct Confirmation {
    words: Words,
    #[serde(default)]
    requested: PairOffer,
}

#[derive(Clone)]
pub struct Node {
    socket: PathBuf,
    cli: PathBuf,
    config_dir: Option<PathBuf>,
}

impl Node {
    pub fn new(socket: impl Into<PathBuf>) -> Self {
        Self {
            socket: socket.into(),
            cli: "gptadmin".into(),
            config_dir: None,
        }
    }

    pub fn with_cli(mut self, executable: impl Into<PathBuf>) -> Self {
        self.cli = executable.into();
        self
    }

    /// Select the host configuration for invitations and direct control.
    pub fn with_config_dir(mut self, dir: impl Into<PathBuf>) -> Self {
        self.config_dir = Some(dir.into());
        self
    }

    fn command(&self, action: &str) -> Command {
        let mut cmd = Command::new(&self.cli);
        cmd.arg(action)
            .env("GPTADMIN_MESH_CORE_SOCKET", &self.socket);
        if let Some(dir) = &self.config_dir {
            cmd.env("GPTADMIN_CONFIG_DIR", dir);
        }
        cmd
    }

    // Publish while the listener is alive, before waiting for confirmation.
    pub fn invite(
        &self,
        target: &str,
        guest: &str,
        pair_socket: &Path,
        ttl_seconds: u32,
        publish: impl FnOnce(Invitation) -> io::Result<()>,
    ) -> io::Result<Words> {
        self.invite_with_offer(
            target,
            guest,
            pair_socket,
            ttl_seconds,
            &PairOffer::default(),
            publish,
        )
    }

    pub fn invite_with_offer(
        &self,
        target: &str,
        guest: &str,
        pair_socket: &Path,
        ttl_seconds: u32,
        offer: &PairOffer,
        publish: impl FnOnce(Invitation) -> io::Result<()>,
    ) -> io::Result<Words> {
        let mut cmd = self.command("invite");
        cmd.args([target, "--peer", guest, "--socket"])
            .arg(pair_socket)
            .arg("--ttl")
            .arg(ttl_seconds.to_string())
            .arg("--json");
        offer.append(&mut cmd);
        let mut process = McpStdio::spawn(&mut cmd)?;
        process.close_input();
        let mut reader = BufReader::new(process.output());
        publish(read_json(&mut reader)?)?;
        let confirmation: Confirmation = read_json(&mut reader)?;
        require_eof(&mut reader)?;
        process.finish()?;
        Ok(confirmation.words)
    }

    pub fn pair(&self, ticket: &str) -> io::Result<(Connection, Words)> {
        if ticket.len() > 2048 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "invalid_or_expired_invitation",
            ));
        }
        // CLI pair always saves. Keep that private until Connection::save is requested.
        let dir = Arc::new(
            tempfile::Builder::new()
                .permissions(std::fs::Permissions::from_mode(0o700))
                .tempdir()?,
        );
        let mut cmd = self.command("pair");
        cmd.args(["-", "--json"])
            .env("GPTADMIN_CONFIG_DIR", dir.path());
        let result: Confirmation = control(&mut cmd, ticket.as_bytes())?;
        let target = storage::paired_target(dir.path())?;
        Ok((
            Connection {
                node: self.clone(),
                target,
                dir,
                requested: result.requested,
            },
            result.words,
        ))
    }

    pub fn connect(&self, dir: &Path, target: &str) -> io::Result<McpStdio> {
        self.connect_with_keys(dir, target, None)
    }

    pub fn connect_private(
        &self,
        dir: &Path,
        target: &str,
        keys: DirectKeys<'_>,
    ) -> io::Result<McpStdio> {
        self.connect_with_keys(dir, target, Some(keys))
    }

    fn connect_with_keys(
        &self,
        dir: &Path,
        target: &str,
        keys: Option<DirectKeys<'_>>,
    ) -> io::Result<McpStdio> {
        let mut cmd = self.command("connect");
        cmd.arg(target).env("GPTADMIN_CONFIG_DIR", dir);
        if let Some(keys) = keys {
            keys.append(&mut cmd)?;
        }
        McpStdio::spawn(&mut cmd)
    }

    /// Replace host rights with an explicitly chosen set of tools and roots.
    pub fn direct_grant(
        &self,
        service: &str,
        peer: &str,
        access: &PairOffer,
        managed_ref: Option<&str>,
        keys: Option<DirectKeys<'_>>,
    ) -> io::Result<DirectReceipt> {
        let mut cmd = self.command("direct");
        cmd.arg("grant");
        access.append(&mut cmd);
        if let Some(name) = managed_ref {
            cmd.args(["--managed-ref", name]);
        }
        if let Some(keys) = keys {
            keys.append(&mut cmd)?;
        }
        direct(cmd, "grant", service, peer)
    }

    pub fn direct_revoke(&self, service: &str, peer: &str) -> io::Result<DirectReceipt> {
        let mut cmd = self.command("direct");
        cmd.arg("revoke");
        direct(cmd, "revoke", service, peer)
    }

    pub fn stdio(&self, node_binary: &Path, peer: &str, service: &str) -> io::Result<McpStdio> {
        McpStdio::spawn(
            Command::new(node_binary)
                .arg("--mesh-stdio")
                .arg(&self.socket)
                .args([peer, service]),
        )
    }

    pub fn serve_mcp_stdio(&self, shellmcp: &Path) -> io::Result<McpStdio> {
        McpStdio::spawn(
            Command::new(shellmcp)
                .arg("--mcp-stdio")
                .env("GPTADMIN_MESH_CORE_SOCKET", &self.socket),
        )
    }
}

fn direct(mut cmd: Command, action: &str, service: &str, peer: &str) -> io::Result<DirectReceipt> {
    cmd.args(["--service", service, "--peer", peer, "--json"]);
    let receipt: DirectReceipt = control(&mut cmd, &[])?;
    if !receipt.ok
        || receipt.command != "direct"
        || receipt.action != action
        || receipt.service != service
        || receipt.peer != peer
    {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "invalid direct receipt",
        ));
    }
    Ok(receipt)
}

fn control<T: DeserializeOwned>(cmd: &mut Command, input: &[u8]) -> io::Result<T> {
    let mut process = McpStdio::spawn(cmd.stderr(Stdio::piped()))?;
    let mut stderr = process.0.stderr.take().unwrap();
    let errors = std::thread::Builder::new().spawn(move || -> io::Result<Vec<u8>> {
        let mut prefix = Vec::new();
        stderr.by_ref().take(EVENT_LIMIT).read_to_end(&mut prefix)?;
        io::copy(&mut stderr, &mut io::sink())?;
        Ok(prefix)
    })?;
    let result = (|| {
        let sent = process.take_input()?.write_all(input);
        let mut reader = BufReader::new(process.output());
        let event = read_json(&mut reader);
        require_eof(&mut reader)?;
        process.finish()?;
        sent?;
        event
    })();
    let prefix = errors
        .join()
        .map_err(|_| io::Error::other("stderr reader failed"))??;
    match result {
        Err(err) if !prefix.is_empty() => Err(io::Error::new(
            err.kind(),
            format!("{err}: {}", String::from_utf8_lossy(&prefix).trim()),
        )),
        other => other,
    }
}

fn require_eof(reader: &mut impl BufRead) -> io::Result<()> {
    if !reader.fill_buf()?.is_empty() {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "unexpected extra CLI output",
        ));
    }
    Ok(())
}

fn read_json<T: DeserializeOwned>(reader: &mut impl BufRead) -> io::Result<T> {
    let mut line = Vec::new();
    reader.take(EVENT_LIMIT + 1).read_until(b'\n', &mut line)?;
    if line.len() as u64 > EVENT_LIMIT {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "oversized CLI event",
        ));
    }
    Ok(serde_json::from_slice(&line)?)
}

pub struct Connection {
    node: Node,
    target: String,
    dir: Arc<TempDir>,
    requested: PairOffer,
}

impl Connection {
    pub fn target(&self) -> &str {
        &self.target
    }

    pub fn requested(&self) -> &PairOffer {
        &self.requested
    }

    pub fn save(&self, dir: &Path) -> io::Result<()> {
        storage::save(&self.dir, &self.target, dir)
    }

    pub fn stdio(&self) -> io::Result<McpStdio> {
        self.open(None)
    }

    pub fn stdio_private(&self, keys: DirectKeys<'_>) -> io::Result<McpStdio> {
        self.open(Some(keys))
    }

    fn open(&self, keys: Option<DirectKeys<'_>>) -> io::Result<McpStdio> {
        let mut stream = self
            .node
            .connect_with_keys(self.dir.path(), &self.target, keys)?;
        stream.1 = Some(self.dir.clone());
        Ok(stream)
    }
}

pub struct McpStdio(Child, Option<Arc<TempDir>>);

impl McpStdio {
    fn spawn(command: &mut Command) -> io::Result<Self> {
        let child = command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()?;
        Ok(Self(child, None))
    }

    pub fn input(&mut self) -> io::Result<&mut ChildStdin> {
        self.0.stdin.as_mut().ok_or_else(closed)
    }

    pub fn take_input(&mut self) -> io::Result<ChildStdin> {
        self.0.stdin.take().ok_or_else(closed)
    }

    pub fn close_input(&mut self) {
        self.0.stdin.take();
    }

    pub fn output(&mut self) -> &mut ChildStdout {
        self.0.stdout.as_mut().unwrap()
    }

    // Close any detached input and drain replies before waiting.
    pub fn finish(mut self) -> io::Result<()> {
        let status = self.0.wait()?;
        if !status.success() {
            return Err(io::Error::other(format!("Bez Hands exited with {status}")));
        }
        Ok(())
    }
}

fn closed() -> io::Error {
    io::Error::new(io::ErrorKind::BrokenPipe, "MCP input closed")
}

impl Drop for McpStdio {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}
