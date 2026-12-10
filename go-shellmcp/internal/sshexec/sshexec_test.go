package sshexec

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// --- ConfigFromEnv ---------------------------------------------------

func TestConfigFromEnv_DisabledWhenNoHost(t *testing.T) {
	t.Setenv("SSH_HOST", "")
	cfg := ConfigFromEnv()
	if cfg.Enabled() {
		t.Fatalf("expected zero config to be disabled, got %+v", cfg)
	}
	if _, err := New(cfg); err == nil {
		t.Fatalf("expected New to reject empty host")
	}
}

func TestConfigFromEnv_ParsesAllFields(t *testing.T) {
	t.Setenv("SSH_HOST", "example.com")
	t.Setenv("SSH_PORT", "2222")
	t.Setenv("SSH_USER", "alice")
	t.Setenv("SSH_KEY_FILE", "/path/to/key")
	t.Setenv("SSH_KEY", "")
	t.Setenv("SSH_PASSWORD", "s3cret")
	t.Setenv("SSH_KNOWN_HOSTS_FILE", "/etc/ssh/known_hosts")
	t.Setenv("SSH_TIMEOUT_S", "45")

	cfg := ConfigFromEnv()
	if cfg.Host != "example.com" {
		t.Errorf("host: got %q", cfg.Host)
	}
	if cfg.Port != 2222 {
		t.Errorf("port: got %d", cfg.Port)
	}
	if cfg.User != "alice" {
		t.Errorf("user: got %q", cfg.User)
	}
	if cfg.KeyPath != "/path/to/key" {
		t.Errorf("key path: got %q", cfg.KeyPath)
	}
	if cfg.Password != "s3cret" {
		t.Errorf("password: got %q", cfg.Password)
	}
	if cfg.KnownHosts != "/etc/ssh/known_hosts" {
		t.Errorf("known_hosts: got %q", cfg.KnownHosts)
	}
	if cfg.Timeout.Seconds() != 45 {
		t.Errorf("timeout: got %s", cfg.Timeout)
	}
	if got := cfg.Addr(); got != "example.com:2222" {
		t.Errorf("addr: got %q", got)
	}
}

func TestConfigFromEnv_Defaults(t *testing.T) {
	t.Setenv("SSH_HOST", "h")
	t.Setenv("SSH_PORT", "")
	t.Setenv("SSH_USER", "u")
	t.Setenv("SSH_TIMEOUT_S", "")

	cfg := ConfigFromEnv()
	if cfg.Port != 22 {
		t.Errorf("default port: got %d want 22", cfg.Port)
	}
	if cfg.Timeout.Seconds() != 300 {
		t.Errorf("default timeout: got %s want 300s", cfg.Timeout)
	}
}

func TestConfigFromEnv_SSHKeyWinsOverSSHKeyFile(t *testing.T) {
	t.Setenv("SSH_HOST", "h")
	t.Setenv("SSH_USER", "u")
	t.Setenv("SSH_KEY_FILE", "/old/path")
	t.Setenv("SSH_KEY", "/new/path")

	cfg := ConfigFromEnv()
	if cfg.KeyPath != "/new/path" {
		t.Errorf("SSH_KEY should win; got %q", cfg.KeyPath)
	}
}

func TestConfigFromEnv_BadPortFallsBackToDefault(t *testing.T) {
	t.Setenv("SSH_HOST", "h")
	t.Setenv("SSH_USER", "u")
	t.Setenv("SSH_PORT", "not-a-number")
	cfg := ConfigFromEnv()
	if cfg.Port != 22 {
		t.Errorf("bad port should default to 22; got %d", cfg.Port)
	}
}

// --- New validation --------------------------------------------------

func TestNew_RejectsNoUser(t *testing.T) {
	_, err := New(Config{Host: "h"})
	if err == nil || !strings.Contains(err.Error(), "SSH_USER") {
		t.Fatalf("expected SSH_USER error, got %v", err)
	}
}

func TestNew_RejectsMissingCredentials(t *testing.T) {
	_, err := New(Config{Host: "h", User: "u"})
	if err == nil || !strings.Contains(err.Error(), "SSH_KEY_FILE") {
		t.Fatalf("expected missing-creds error, got %v", err)
	}
}

func TestNew_RejectsBadKeyFile(t *testing.T) {
	_, err := New(Config{Host: "h", User: "u", KeyPath: "/no/such/file"})
	if err == nil || !strings.Contains(err.Error(), "load key") {
		t.Fatalf("expected key-load error, got %v", err)
	}
}

func TestNew_AcceptsValidKeyFile(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	writeEd25519Key(t, keyPath, nil)

	hostKey, err := generateHostKey()
	if err != nil {
		t.Fatalf("host key: %v", err)
	}
	knownHosts := writeKnownHosts(t, "h:22", hostKey.PublicKey())
	client, err := New(Config{Host: "h", User: "u", KeyPath: keyPath, KnownHosts: knownHosts})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if client.Host() != "h" {
		t.Errorf("host() = %q", client.Host())
	}
	if client.Close() != nil {
		t.Errorf("Close should be no-op")
	}
}

func TestNew_AcceptsPassword(t *testing.T) {
	hostKey, err := generateHostKey()
	if err != nil {
		t.Fatalf("host key: %v", err)
	}
	knownHosts := writeKnownHosts(t, "h:22", hostKey.PublicKey())
	client, err := New(Config{Host: "h", User: "u", Password: "p", KnownHosts: knownHosts})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if client == nil {
		t.Fatal("expected client")
	}
}

func TestNew_RequiresKnownHosts(t *testing.T) {
	for _, path := range []string{"", " \t\n"} {
		t.Run(fmt.Sprintf("path=%q", path), func(t *testing.T) {
			client, err := New(Config{Host: "h", User: "u", Password: "p", KnownHosts: path})
			if err == nil || !strings.Contains(err.Error(), "SSH_KNOWN_HOSTS_FILE") {
				t.Fatalf("expected required known_hosts error, got client=%v err=%v", client, err)
			}
			if client != nil {
				t.Fatal("an unverified SSH client must not be constructed")
			}
		})
	}
}

func TestNew_RejectsMissingKnownHostsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing_known_hosts")
	client, err := New(Config{Host: "h", User: "u", Password: "p", KnownHosts: path})
	if err == nil || !strings.Contains(err.Error(), "known_hosts") {
		t.Fatalf("expected missing known_hosts error, got client=%v err=%v", client, err)
	}
	if client != nil {
		t.Fatal("an unverified SSH client must not be constructed")
	}
}

func TestNew_BadKnownHostsFile(t *testing.T) {
	// Malformed trust data must fail initialization, before any connection.
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad_known_hosts")
	if err := os.WriteFile(bad, []byte("this is not a known_hosts line\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, err := New(Config{Host: "h", User: "u", Password: "p", KnownHosts: bad})
	if err == nil {
		t.Fatalf("expected error from garbage known_hosts")
	}
}

func TestNew_VerifiesConfiguredHostKey(t *testing.T) {
	trusted, err := generateHostKey()
	if err != nil {
		t.Fatalf("trusted host key: %v", err)
	}
	other, err := generateHostKey()
	if err != nil {
		t.Fatalf("other host key: %v", err)
	}
	const addr = "router.example:2222"
	path := writeKnownHosts(t, addr, trusted.PublicKey())
	client, err := New(Config{Host: "router.example", Port: 2222, User: "u", Password: "p", KnownHosts: path})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2222}
	for _, tc := range []struct {
		name      string
		addr      string
		key       ssh.PublicKey
		wantError bool
	}{
		{name: "trusted", addr: addr, key: trusted.PublicKey()},
		{name: "changed key", addr: addr, key: other.PublicKey(), wantError: true},
		{name: "unknown host", addr: "unknown.example:2222", key: trusted.PublicKey(), wantError: true},
		{name: "different port", addr: "router.example:22", key: trusted.PublicKey(), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := client.clientConfig.HostKeyCallback(tc.addr, remote, tc.key)
			if (err != nil) != tc.wantError {
				t.Fatalf("host-key verification error = %v, wantError = %v", err, tc.wantError)
			}
		})
	}
}

func TestNewHostKeyAlgorithmsUseKnownHostsMatching(t *testing.T) {
	trusted, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	other := generateECDSAHostKey(t)
	const addr = "router.example:2222"
	normalized := knownhosts.Normalize(addr)
	wildcard := knownhosts.Normalize("*.example:2222")
	for _, tc := range []struct {
		name    string
		pattern string
		unknown bool
	}{
		{name: "hostname and nondefault port", pattern: normalized},
		{name: "hashed hostname", pattern: knownhosts.HashHostname(normalized)},
		{name: "wildcard", pattern: wildcard},
		{name: "negation excludes another host", pattern: "!" + knownhosts.Normalize("other.example:2222") + "," + wildcard},
		{name: "negation excludes target", pattern: "!" + normalized + "," + wildcard, unknown: true},
		{name: "different port", pattern: knownhosts.Normalize("router.example:22"), unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contents := knownhosts.Line([]string{"other.invalid:2222"}, other.PublicKey()) + "\n" +
				tc.pattern + " " + string(ssh.MarshalAuthorizedKey(trusted.PublicKey()))
			client, err := New(Config{Host: "router.example", Port: 2222, User: "u", Password: "p", KnownHosts: writeKnownHostsContents(t, contents)})
			if tc.unknown {
				if err == nil || !strings.Contains(err.Error(), "knownhosts: key is unknown") {
					t.Fatalf("expected unknown target, got client=%v err=%v", client, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(client.clientConfig.HostKeyAlgorithms, []string{ssh.KeyAlgoED25519}) {
				t.Fatalf("algorithms must use only this target's trust: %v", client.clientConfig.HostKeyAlgorithms)
			}
		})
	}
}

func TestSelectTrustedHostKeyAlgorithms(t *testing.T) {
	supported := []string{
		ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01, ssh.CertAlgoED25519v01,
		ssh.KeyAlgoECDSA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoED25519,
	}
	for _, tc := range []struct {
		name    string
		trusted []trustedHostKey
		want    []string
	}{
		{name: "no target trust"},
		{name: "ED25519 only", trusted: []trustedHostKey{{keyType: ssh.KeyAlgoED25519}}, want: []string{ssh.KeyAlgoED25519}},
		{name: "RSA uses only SHA2 aliases", trusted: []trustedHostKey{{keyType: ssh.KeyAlgoRSA}}, want: []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}},
		{name: "RSA certificate uses SHA2 aliases", trusted: []trustedHostKey{{keyType: ssh.CertAlgoRSAv01}}, want: []string{ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01}},
		{name: "certificate key format", trusted: []trustedHostKey{{keyType: ssh.CertAlgoED25519v01}}, want: []string{ssh.CertAlgoED25519v01}},
		{name: "CA can sign another key type", trusted: []trustedHostKey{{keyType: ssh.KeyAlgoED25519, certAuthority: true}}, want: []string{ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01, ssh.CertAlgoED25519v01}},
		{name: "CA does not enable its plain key", trusted: []trustedHostKey{{keyType: ssh.KeyAlgoRSA, certAuthority: true}}, want: []string{ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01, ssh.CertAlgoED25519v01}},
		{name: "duplicate trust preserves supported order", trusted: []trustedHostKey{{keyType: ssh.KeyAlgoED25519}, {keyType: ssh.KeyAlgoECDSA256}, {keyType: ssh.KeyAlgoED25519}}, want: []string{ssh.KeyAlgoECDSA256, ssh.KeyAlgoED25519}},
		{name: "CA plus plain pin", trusted: []trustedHostKey{{keyType: ssh.KeyAlgoRSA, certAuthority: true}, {keyType: ssh.KeyAlgoED25519}}, want: []string{ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01, ssh.CertAlgoED25519v01, ssh.KeyAlgoED25519}},
		{name: "legacy DSA has no supported algorithm", trusted: []trustedHostKey{{keyType: ssh.InsecureKeyAlgoDSA}}},
		{name: "unknown key format", trusted: []trustedHostKey{{keyType: "unknown-key-format"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeTrust, beforeSupported := slices.Clone(tc.trusted), slices.Clone(supported)
			if got := selectTrustedHostKeyAlgorithms(tc.trusted, supported); !slices.Equal(got, tc.want) {
				t.Fatalf("algorithms = %v, want %v", got, tc.want)
			}
			if !slices.Equal(tc.trusted, beforeTrust) || !slices.Equal(supported, beforeSupported) {
				t.Fatal("selection mutated its input snapshot")
			}
		})
	}
	if got := selectTrustedHostKeyAlgorithms([]trustedHostKey{{keyType: ssh.KeyAlgoED25519}}, nil); len(got) != 0 {
		t.Fatalf("no supported algorithms must produce no selection: %v", got)
	}
}

func TestIsCertAuthorityLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want bool
	}{
		{name: "empty"},
		{name: "blank", line: " \t\r"},
		{name: "comment", line: "# @cert-authority is only a comment"},
		{name: "ordinary host key", line: "router.example ssh-ed25519 key"},
		{name: "marker in trailing comment", line: "router.example ssh-ed25519 key @cert-authority"},
		{name: "CA", line: "@cert-authority *.example ssh-ed25519 key", want: true},
		{name: "CA with whitespace", line: " \t@cert-authority\t[router.example]:2222 ssh-rsa key\r", want: true},
		{name: "revoked", line: "@revoked * ssh-ed25519 key"},
		{name: "different marker", line: "@cert-authority-other *.example ssh-ed25519 key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCertAuthorityLine(tc.line); got != tc.want {
				t.Fatalf("marker = %v, want %v", got, tc.want)
			}
		})
	}
}

// --- key parsing helpers --------------------------------------------

func TestLoadSignerFromBytes_Ed25519(t *testing.T) {
	_, pemBytes := generateEd25519Key(t)
	signer, err := LoadSignerFromBytes(pemBytes, "")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if signer == nil {
		t.Fatal("nil signer")
	}
}

func TestLoadSignerFromBytes_BadPEM(t *testing.T) {
	_, err := LoadSignerFromBytes([]byte("not pem"), "")
	if err == nil {
		t.Fatal("expected parse error")
	}
}

// --- helpers --------------------------------------------------------

func generateEd25519Key(t *testing.T) (ed25519.PrivateKey, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("ssh.MarshalPrivateKey: %v", err)
	}
	return priv, pem.EncodeToMemory(pemBlock)
}

func writeEd25519Key(t *testing.T, path string, passphrase []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("ssh.MarshalPrivateKey: %v", err)
	}
	// passphrase parameter reserved for future use; ed25519 PEM keys
	// in this library aren't passphrase-encryptable.
	_ = passphrase
	if err := os.WriteFile(path, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
}

func writeKnownHosts(t *testing.T, addr string, key ssh.PublicKey) string {
	t.Helper()
	line := knownhosts.Line([]string{addr}, key) + "\n"
	return writeKnownHostsContents(t, line)
}

func writeKnownHostsContents(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	return path
}

// Silence unused warnings for helpers that are referenced for parity
// with future test additions.
var _ = x509.MarshalPKCS8PrivateKey

func init() {
	// Ensure a known context helper compiles against the std lib on
	// older toolchains.
	_ = context.Background
}

// ---------- ComposeCmd unit tests ----------

func TestComposeCmd(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
		cwd  string
		env  map[string]string
		want string
	}{
		{name: "empty command", cwd: "/tmp"},
		{name: "blank command", cmd: " \t\n", cwd: "/tmp"},
		{name: "plain command", cmd: "echo hi", want: `/bin/sh -c 'echo hi'`},
		{name: "blank cwd", cmd: "pwd", cwd: " \t", want: `/bin/sh -c 'pwd'`},
		{name: "cwd with spaces", cmd: "pwd", cwd: " /tmp path ", want: `cd '/tmp path' && /bin/sh -c 'pwd'`},
		{name: "quoted cwd", cmd: "pwd", cwd: "/tmp/it's here", want: `cd '/tmp/it'\''s here' && /bin/sh -c 'pwd'`},
		{name: "sorted environment", cmd: "env", env: map[string]string{"FOO": "bar", "BAZ": "qux"}, want: `BAZ='qux' FOO='bar' /bin/sh -c 'env'`},
		{name: "cwd and environment", cmd: "env", cwd: "/tmp", env: map[string]string{"K": "V"}, want: `cd '/tmp' && K='V' /bin/sh -c 'env'`},
		{name: "empty environment value", cmd: "env", env: map[string]string{"VALUE": ""}, want: `VALUE='' /bin/sh -c 'env'`},
		{name: "quoted environment value", cmd: "env", env: map[string]string{"VALUE": `{"body":"it's bounded $HOME"}`}, want: `VALUE='{"body":"it'\''s bounded $HOME"}' /bin/sh -c 'env'`},
		{name: "invalid environment name", cmd: "true", env: map[string]string{"BAD;touch /tmp/no": "x"}, want: "false"},
		{name: "empty environment name", cmd: "true", env: map[string]string{"": "x"}, want: "false"},
		{name: "digit starts environment name", cmd: "true", env: map[string]string{"1VALUE": "x"}, want: "false"},
		{name: "quoted command", cmd: "echo it's me", want: `/bin/sh -c 'echo it'\''s me'`},
		{name: "explicit Bash remains explicit", cmd: `bash -lc 'printf hi'`, want: `/bin/sh -c 'bash -lc '\''printf hi'\'''`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComposeCmd(tc.cmd, tc.cwd, tc.env); got != tc.want {
				t.Fatalf("compose = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestComposeCmdForUser(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cmd           string
		cwd           string
		env           map[string]string
		runAsUser     string
		transportUser string
		want          string
	}{
		{name: "empty command does not sudo", runAsUser: "alice", transportUser: "root"},
		{name: "default user", cmd: "id", transportUser: "root", want: `/bin/sh -c 'id'`},
		{name: "same user", cmd: "id", runAsUser: "alice", transportUser: "alice", want: `/bin/sh -c 'id'`},
		{name: "explicit root preserves transport behavior", cmd: "id", runAsUser: "root", transportUser: "alice", want: `/bin/sh -c 'id'`},
		{name: "root transport drops privileges", cmd: "id", runAsUser: "alice", transportUser: "root", want: `sudo -H -u 'alice' -- /bin/sh -c '/bin/sh -c '\''id'\'''`},
		{name: "quoted user", cmd: "id", runAsUser: "o'brien", transportUser: "root", want: `sudo -H -u 'o'\''brien' -- /bin/sh -c '/bin/sh -c '\''id'\'''`},
		{name: "cwd and environment inside sudo", cmd: "id", cwd: "/tmp path", env: map[string]string{"K": "V"}, runAsUser: "alice", transportUser: "root", want: `sudo -H -u 'alice' -- /bin/sh -c 'cd '\''/tmp path'\'' && K='\''V'\'' /bin/sh -c '\''id'\'''`},
		{name: "invalid environment does not sudo", cmd: "id", env: map[string]string{"BAD NAME": "x"}, runAsUser: "alice", transportUser: "root", want: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComposeCmdForUser(tc.cmd, tc.cwd, tc.env, tc.runAsUser, tc.transportUser); got != tc.want {
				t.Fatalf("compose = %q, want %q", got, tc.want)
			}
		})
	}
}

// ---------- Enabled truth table ----------

func TestConfigEnabledTruthTable(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want bool
	}{
		{"empty", Config{}, false},
		{"host only", Config{Host: "h"}, true},
		{"user only", Config{User: "u"}, false},
		{"both", Config{Host: "h", User: "u"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.Enabled(); got != tc.want {
				t.Fatalf("Enabled()=%v want %v", got, tc.want)
			}
		})
	}
}

// ---------- in-process SSH server ----------

// fakeServer stands up an SSH server on 127.0.0.1 with a test-only
// password and command runner. Most tests use a tiny shim; the POSIX
// composition test uses a real shell. All connections stay on loopback.
type fakeServer struct {
	listener net.Listener
	addr     string
	hostKey  ssh.Signer
	hostKeys []ssh.Signer
	password string
	run      func(string) (stdout, stderr string, code int)
}

func newFakeServer(t *testing.T, password string, hostKeys ...ssh.Signer) *fakeServer {
	t.Helper()
	return newFakeServerWithRunner(t, password, func(cmd string) (string, string, int) {
		return shimRun(stripShellWrapper(cmd))
	}, hostKeys...)
}

func newFakeServerWithRunner(t *testing.T, password string, run func(string) (string, string, int), hostKeys ...ssh.Signer) *fakeServer {
	t.Helper()
	if len(hostKeys) == 0 {
		hostKey, err := generateHostKey()
		if err != nil {
			t.Fatalf("host key: %v", err)
		}
		hostKeys = []ssh.Signer{hostKey}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeServer{
		listener: ln,
		addr:     ln.Addr().String(),
		hostKey:  hostKeys[0],
		hostKeys: append([]ssh.Signer(nil), hostKeys...),
		password: password,
		run:      run,
	}
	go s.serve()
	return s
}

func (s *fakeServer) Close() { _ = s.listener.Close() }

func (s *fakeServer) serve() {
	for {
		nconn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handle(nconn)
	}
}

func (s *fakeServer) handle(nconn net.Conn) {
	defer nconn.Close()
	config := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if string(pass) == s.password {
				return nil, nil
			}
			return nil, fmt.Errorf("bad password")
		},
	}
	for _, key := range s.hostKeys {
		config.AddHostKey(key)
	}
	sshConn, chans, reqs, err := ssh.NewServerConn(nconn, config)
	if err != nil {
		return
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "")
			continue
		}
		ch, requests, err := newCh.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(ch, requests)
	}
}

func (s *fakeServer) handleSession(ch ssh.Channel, requests <-chan *ssh.Request) {
	for req := range requests {
		if req.Type != "exec" {
			_ = req.Reply(false, nil)
			ch.Close()
			return
		}
		payload := req.Payload
		if len(payload) < 4 {
			_ = req.Reply(false, nil)
			ch.Close()
			return
		}
		cmdLen := binary.BigEndian.Uint32(payload[:4])
		cmd := string(payload[4 : 4+cmdLen])
		_ = req.Reply(true, nil)
		s.runCommand(ch, cmd)
		ch.Close()
		return
	}
}

// runCommand sends the selected runner's result through the real SSH channel.
func (s *fakeServer) runCommand(ch ssh.Channel, cmd string) {
	out, errOut, rc := s.run(cmd)
	if out != "" {
		_, _ = io.WriteString(ch, out)
	}
	if errOut != "" {
		_, _ = ch.Stderr().Write([]byte(errOut))
	}
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct {
		Status uint32
	}{Status: uint32(rc)}))
}

// stripShellWrapper unwraps a `/bin/sh -c '...'` or `cd '...' && /bin/sh -c '...'`
// style remote command so the shim sees the inner command.
func stripShellWrapper(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	const marker = "/bin/sh -c "
	idx := strings.LastIndex(cmd, marker)
	if idx == -1 {
		return cmd
	}
	body := cmd[idx+len(marker):]
	if !strings.HasSuffix(body, "'") || len(body) < 2 {
		return cmd
	}
	body = body[1 : len(body)-1]
	body = strings.ReplaceAll(body, `'\\''`, `'`)
	return body
}

func shimRun(cmd string) (string, string, int) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", "", 0
	}
	if cmd == "false" {
		return "", "", 1
	}
	if strings.HasPrefix(cmd, "exit ") {
		var n int
		_, _ = fmt.Sscanf(cmd, "exit %d", &n)
		return "", "", n
	}
	if cmd == "pwd" {
		return "/tmp\n", "", 0
	}
	if strings.HasPrefix(cmd, "echo ") {
		arg := strings.TrimPrefix(cmd, "echo ")
		// honour trailing \n as the remote shell would
		return arg + "\n", "", 0
	}
	if cmd == "env" {
		return "", "", 0
	}
	return "", "shim: unknown: " + cmd, 127
}

func generateHostKey() (ssh.Signer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}

func generateECDSAHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func generateRSAHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func newTestSSHClient(t *testing.T, fs *fakeServer, knownHosts string) *Client {
	t.Helper()
	host, portStr, _ := net.SplitHostPort(fs.addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	client, err := New(Config{
		Host: host, Port: port, User: "tester", Password: "p",
		KnownHosts: knownHosts, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, algorithm := range client.clientConfig.HostKeyAlgorithms {
		if slices.Contains(ssh.InsecureAlgorithms().HostKeys, algorithm) {
			t.Fatalf("insecure host-key algorithm enabled: %s", algorithm)
		}
	}
	return client
}

// TestComposeCmdRunsWithPOSIXShell checks the real SSH exec path and actual
// /bin/sh parsing. PATH contains no programs, so an implicit "bash" fails.
func TestComposeCmdRunsWithPOSIXShell(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skipf("POSIX shell is unavailable: %v", err)
	}
	noPrograms := t.TempDir()
	cwd := filepath.Join(t.TempDir(), "it's a POSIX workspace")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	fs := newFakeServerWithRunner(t, "p", func(command string) (string, string, int) {
		process := exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
		process.Env = []string{"PATH=" + noPrograms}
		var stdout, stderr bytes.Buffer
		process.Stdout, process.Stderr = &stdout, &stderr
		if err := process.Run(); err != nil {
			if process.ProcessState != nil {
				return stdout.String(), stderr.String(), process.ProcessState.ExitCode()
			}
			return stdout.String(), err.Error(), 127
		}
		return stdout.String(), stderr.String(), 0
	})
	defer fs.Close()
	client := newTestSSHClient(t, fs, writeKnownHosts(t, fs.addr, fs.hostKey.PublicKey()))
	value := `{"body":"it's bounded $HOME"}` + "\nsecond line"
	command := ComposeCmdForUser(`printf '%s\n' "$PWD" "$VALUE"`, cwd, map[string]string{"VALUE": value}, "tester", "tester")
	result, err := client.Run(t.Context(), command, 5*time.Second)
	if err != nil || result.ReturnCode != 0 || result.Stderr != "" {
		t.Fatalf("POSIX SSH command failed: result=%+v err=%v", result, err)
	}
	if want := cwd + "\n" + value + "\n"; result.Stdout != want {
		t.Fatalf("cwd/environment did not survive POSIX quoting: got %q, want %q", result.Stdout, want)
	}
}

// TestDialAndRunAgainstFakeServer exercises the full New -> Run path
// against an in-process SSH server so the test is hermetic but still
// covers wire format, session lifecycle, and result shaping.
func TestNewAndRunAgainstFakeServer(t *testing.T) {
	fs := newFakeServer(t, "hunter2")
	defer fs.Close()
	host, portStr, _ := net.SplitHostPort(fs.addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	cfg := Config{
		Host:       host,
		Port:       port,
		User:       "tester",
		Password:   "hunter2",
		KnownHosts: writeKnownHosts(t, fs.addr, fs.hostKey.PublicKey()),
		Timeout:    5 * time.Second,
	}
	client, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close()

	t.Run("echo via Run", func(t *testing.T) {
		res, err := client.Run(context.Background(), "echo hello", 5*time.Second)
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.ReturnCode != 0 {
			t.Fatalf("want 0 got %d", res.ReturnCode)
		}
		if !strings.Contains(res.Stdout, "hello") {
			t.Fatalf("stdout missing hello: %+v", res)
		}
	})

	t.Run("non-zero exit code surfaces", func(t *testing.T) {
		res, err := client.Run(context.Background(), "false", 5*time.Second)
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.ReturnCode == 0 {
			t.Fatalf("want nonzero return code: %+v", res)
		}
	})

	t.Run("explicit exit code propagates", func(t *testing.T) {
		res, _ := client.Run(context.Background(), "exit 42", 5*time.Second)
		if res.ReturnCode != 42 {
			t.Fatalf("want 42 got %+v", res)
		}
	})

	t.Run("RunStream emits stdout/exit events", func(t *testing.T) {
		var events []map[string]any
		var mu sync.Mutex
		client.RunStream(context.Background(), "echo streamed", 5*time.Second, func(e map[string]any) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		})
		if len(events) == 0 {
			t.Fatalf("no events emitted")
		}
		var gotStdout, gotExit bool
		for _, e := range events {
			switch e["type"] {
			case "stdout":
				if s, _ := e["data"].(string); strings.Contains(s, "streamed") {
					gotStdout = true
				}
			case "exit":
				gotExit = true
			}
		}
		if !gotStdout || !gotExit {
			t.Fatalf("missing events: gotStdout=%v gotExit=%v", gotStdout, gotExit)
		}
	})

	t.Run("RunStream nil callback is safe", func(t *testing.T) {
		client.RunStream(context.Background(), "echo noop", 5*time.Second, nil)
	})

	t.Run("Run empty cmd", func(t *testing.T) {
		_, err := client.Run(context.Background(), "", 5*time.Second)
		if err == nil {
			t.Fatalf("expected empty-cmd error")
		}
	})
}

func TestRunSelectsTrustedHostKeyAmongServerOffers(t *testing.T) {
	untrusted := generateECDSAHostKey(t)
	trusted, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, "p", untrusted, trusted)
	defer fs.Close()
	client := newTestSSHClient(t, fs, writeKnownHosts(t, fs.addr, trusted.PublicKey()))
	callback := client.clientConfig.HostKeyCallback
	client.clientConfig.HostKeyCallback = func(host string, remote net.Addr, key ssh.PublicKey) error {
		t.Logf("negotiated host key type: %s", key.Type())
		return callback(host, remote, key)
	}
	result, err := client.Run(context.Background(), "echo trusted-host", 5*time.Second)
	if err != nil || result.ReturnCode != 0 || result.Stdout != "trusted-host\n" {
		t.Fatalf("trusted offered host key was not selected: result=%+v err=%v", result, err)
	}
}

func TestRunUsesRSASHA2ForTrustedRSAHostKey(t *testing.T) {
	trusted := generateRSAHostKey(t)
	untrusted := generateECDSAHostKey(t)
	for _, algorithm := range []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512} {
		t.Run(algorithm, func(t *testing.T) {
			limited, err := ssh.NewSignerWithAlgorithms(trusted.(ssh.AlgorithmSigner), []string{algorithm})
			if err != nil {
				t.Fatal(err)
			}
			fs := newFakeServer(t, "p", untrusted, limited)
			defer fs.Close()
			client := newTestSSHClient(t, fs, writeKnownHosts(t, fs.addr, trusted.PublicKey()))
			if !slices.Equal(client.clientConfig.HostKeyAlgorithms, []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}) {
				t.Fatalf("RSA trust must use SHA2 aliases: %v", client.clientConfig.HostKeyAlgorithms)
			}
			result, err := client.Run(context.Background(), "echo rsa-host", 5*time.Second)
			if err != nil || result.ReturnCode != 0 || result.Stdout != "rsa-host\n" {
				t.Fatalf("RSA SHA2 handshake failed: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestRunVerifiesHostCertificatesUsingTrustedCA(t *testing.T) {
	ca, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	wrongCA, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	hostKey := generateRSAHostKey(t)
	for _, tc := range []struct {
		name       string
		algorithm  string
		principal  string
		trustedCA  ssh.Signer
		revokedKey ssh.PublicKey
		wantError  string
	}{
		{name: "RSA SHA256 certificate from ED25519 CA", algorithm: ssh.KeyAlgoRSASHA256, principal: "127.0.0.1", trustedCA: ca},
		{name: "RSA SHA512 certificate from ED25519 CA", algorithm: ssh.KeyAlgoRSASHA512, principal: "127.0.0.1", trustedCA: ca},
		{name: "untrusted CA", algorithm: ssh.KeyAlgoRSASHA512, principal: "127.0.0.1", trustedCA: wrongCA, wantError: "no authorities for hostname"},
		{name: "wrong principal", algorithm: ssh.KeyAlgoRSASHA512, principal: "other.example", trustedCA: ca, wantError: "not in the set of valid principals"},
		{name: "revoked CA", algorithm: ssh.KeyAlgoRSASHA512, principal: "127.0.0.1", trustedCA: ca, revokedKey: ca.PublicKey(), wantError: "revoked"},
		{name: "revoked certified host key", algorithm: ssh.KeyAlgoRSASHA512, principal: "127.0.0.1", trustedCA: ca, revokedKey: hostKey.PublicKey(), wantError: "revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			certificate := &ssh.Certificate{
				Key: hostKey.PublicKey(), CertType: ssh.HostCert,
				ValidPrincipals: []string{tc.principal}, ValidBefore: ssh.CertTimeInfinity,
			}
			if err := certificate.SignCert(rand.Reader, ca); err != nil {
				t.Fatal(err)
			}
			limited, err := ssh.NewSignerWithAlgorithms(hostKey.(ssh.AlgorithmSigner), []string{tc.algorithm})
			if err != nil {
				t.Fatal(err)
			}
			certSigner, err := ssh.NewCertSigner(certificate, limited)
			if err != nil {
				t.Fatal(err)
			}
			fs := newFakeServer(t, "p", generateECDSAHostKey(t), certSigner)
			defer fs.Close()
			contents := "# fixture with leading blank lines and marker whitespace\n\n\t@cert-authority\t" +
				knownhosts.Line([]string{fs.addr}, tc.trustedCA.PublicKey()) + "\n"
			if tc.revokedKey != nil {
				contents += "@revoked " + knownhosts.Line([]string{"*"}, tc.revokedKey) + "\n"
			}
			client := newTestSSHClient(t, fs, writeKnownHostsContents(t, contents))
			for _, algorithm := range client.clientConfig.HostKeyAlgorithms {
				if !strings.HasSuffix(algorithm, "-cert-v01@openssh.com") {
					t.Fatalf("a CA pin must negotiate certificates only: %v", client.clientConfig.HostKeyAlgorithms)
				}
			}
			result, err := client.Run(context.Background(), "echo certificate-host", 5*time.Second)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || result.ReturnCode != -1 || result.Stdout != "" {
					t.Fatalf("certificate trust failure was not preserved: result=%+v err=%v", result, err)
				}
				return
			}
			if err != nil || result.ReturnCode != 0 || result.Stdout != "certificate-host\n" {
				t.Fatalf("trusted certificate handshake failed: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestRunSelectsPlainPinInsteadOfUntrustedCertificate(t *testing.T) {
	trusted, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	hostKey := generateECDSAHostKey(t)
	certificate := &ssh.Certificate{
		Key: hostKey.PublicKey(), CertType: ssh.HostCert,
		ValidPrincipals: []string{"127.0.0.1"}, ValidBefore: ssh.CertTimeInfinity,
	}
	if err := certificate.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}
	certSigner, err := ssh.NewCertSigner(certificate, hostKey)
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, "p", certSigner, trusted)
	defer fs.Close()
	client := newTestSSHClient(t, fs, writeKnownHosts(t, fs.addr, trusted.PublicKey()))
	result, err := client.Run(context.Background(), "echo plain-host", 5*time.Second)
	if err != nil || result.ReturnCode != 0 || result.Stdout != "plain-host\n" {
		t.Fatalf("plain host pin was displaced by an untrusted certificate: result=%+v err=%v", result, err)
	}
}

// TestNewRejectsBadPasswordOnLiveServer makes sure a wrong credential
// surfaces a clear error rather than hanging the dialer. Auth
// rejection happens during the SSH handshake inside Run, since New
// only resolves auth methods (no dial).
func TestNewRejectsBadPasswordOnLiveServer(t *testing.T) {
	fs := newFakeServer(t, "rightpass")
	defer fs.Close()
	host, portStr, _ := net.SplitHostPort(fs.addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	client, err := New(Config{Host: host, Port: port, User: "x", Password: "wrong", KnownHosts: writeKnownHosts(t, fs.addr, fs.hostKey.PublicKey()), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close()
	res, _ := client.Run(context.Background(), "echo hi", 5*time.Second)
	if res.ReturnCode == 0 && res.Error == "" {
		t.Fatalf("expected auth failure, got %+v", res)
	}
}

// This local fixture exercises the SSH handshake, not a deployed executor.
func TestRunRejectsUntrustedHostKey(t *testing.T) {
	hostKey, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t, "p", generateECDSAHostKey(t), hostKey)
	defer fs.Close()
	other, err := generateHostKey()
	if err != nil {
		t.Fatalf("host key: %v", err)
	}
	host, portStr, _ := net.SplitHostPort(fs.addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	client, err := New(Config{
		Host:       host,
		Port:       port,
		User:       "tester",
		Password:   "p",
		KnownHosts: writeKnownHosts(t, fs.addr, other.PublicKey()),
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := client.Run(context.Background(), "echo untrusted", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "knownhosts: key mismatch") {
		t.Fatalf("expected host-key rejection, got result=%+v err=%v", res, err)
	}
	if res.ReturnCode != -1 || res.Stdout != "" {
		t.Fatalf("untrusted host must not execute a command: %+v", res)
	}

	var events []map[string]any
	client.RunStream(context.Background(), "echo untrusted", 5*time.Second, func(event map[string]any) {
		events = append(events, event)
	})
	var gotFailedExit bool
	for _, event := range events {
		switch event["type"] {
		case "stdout":
			t.Fatalf("untrusted host produced stdout: %+v", event)
		case "exit":
			message, _ := event["error"].(string)
			gotFailedExit = event["code"] == -1 && strings.Contains(message, "knownhosts: key mismatch")
		}
	}
	if !gotFailedExit {
		t.Fatalf("host-key rejection must reach the stream caller: %+v", events)
	}
}

// TestDialRefusedHost ensures Run errors are actionable when the
// port is closed. New is a no-network call (the connection opens per
// Run in v1) so the error surfaces during Run.
func TestDialRefusedHost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listener available: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	host, portStr, _ := net.SplitHostPort(addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	hostKey, err := generateHostKey()
	if err != nil {
		t.Fatalf("host key: %v", err)
	}
	client, err := New(Config{Host: host, Port: port, User: "u", Password: "p", KnownHosts: writeKnownHosts(t, addr, hostKey.PublicKey()), Timeout: 500 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close()
	res, runErr := client.Run(context.Background(), "echo hi", 1*time.Second)
	if runErr == nil && res.Error == "" {
		t.Fatalf("expected dial error")
	}
	if res.Error != "" && !strings.Contains(res.Error, "sshexec") {
		t.Fatalf("expected wrapped sshexec error, got %q", res.Error)
	}
}

// unused retention
var _ = bytes.NewBuffer
