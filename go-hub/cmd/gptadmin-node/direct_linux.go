package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
	mesh "github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1"
	"golang.org/x/sys/unix"
)

var (
	directPeer    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	directService = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	errDirect     = errors.New("direct MCP requires private local configuration and valid host grants")
)

type directChange struct {
	Action  string            `json:"action"`
	Service string            `json:"service"`
	Peer    string            `json:"peer"`
	Grant   *mesh.DirectGrant `json:"grant,omitempty"`
	Keys    *directKeyFiles   `json:"keys,omitempty"`
}

type hostGrants struct {
	Service string                      `json:"service"`
	Peers   map[string]mesh.DirectGrant `json:"peers"`
	Private map[string]directApproval   `json:"private,omitempty"`
}

// A writable ancestor would allow replacing a private directory or the MeshD socket.
func trustedPath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
		uid := info.Sys().(*syscall.Stat_t).Uid
		if uid != 0 && uid != uint32(os.Geteuid()) {
			return false
		}
		if info.Mode().Perm()&0022 != 0 && (dir == path || info.Mode()&os.ModeSticky == 0) {
			return false
		}
		if dir == "/" {
			return true
		}
	}
}

func privateObject(info os.FileInfo, mode os.FileMode) bool {
	return info.Mode() == mode && info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func loadGrants(path, service string) (hostGrants, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return hostGrants{Service: service, Peers: make(map[string]mesh.DirectGrant)}, nil
	}
	if err != nil || !privateObject(info, 0600) || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Size() > 1<<20 {
		return hostGrants{}, errDirect
	}
	data, err := os.ReadFile(path)
	var grants hostGrants
	if err != nil || json.Unmarshal(data, &grants) != nil || grants.Service != service || grants.Peers == nil {
		return hostGrants{}, errDirect
	}
	// This file is written only by saveGrants. Reject duplicate, unknown or ambiguous fields.
	canonical, err := json.Marshal(grants)
	if err != nil || !bytes.Equal(data, canonical) {
		return hostGrants{}, errDirect
	}
	return grants, nil
}

func saveGrants(path string, grants hostGrants) error {
	data, err := json.Marshal(grants)
	if err != nil || len(data) > 1<<20 {
		return errDirect
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".grants-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}

func overlapsConfig(root, config string) bool {
	a, errA := filepath.Rel(root, config)
	b, errB := filepath.Rel(config, root)
	return errA != nil || errB != nil || filepath.IsLocal(a) || filepath.IsLocal(b)
}

func safeGrant(grant mesh.DirectGrant, private []string) bool {
	for _, roots := range [][]string{grant.ReadRoots, grant.WriteRoots} {
		for _, root := range roots {
			for _, path := range private {
				if path != "" && overlapsConfig(root, path) {
					return false
				}
			}
		}
	}
	return true
}

func safeApprovals(grants hostGrants, private []string) bool {
	for peer, approval := range grants.Private {
		if _, ok := grants.Peers[peer]; !ok {
			return false
		}
		private = append(private, approval.Files.Private, approval.Files.Peer)
	}
	for _, grant := range grants.Peers {
		if !safeGrant(grant, private) {
			return false
		}
	}
	return true
}

func nextGrants(current hostGrants, change directChange, approval *directApproval, private []string) (hostGrants, bool) {
	if change.Service != current.Service || !directPeer.MatchString(change.Peer) {
		return hostGrants{}, false
	}
	next := hostGrants{current.Service, maps.Clone(current.Peers), maps.Clone(current.Private)}
	switch change.Action {
	case "grant":
		if change.Grant == nil {
			return hostGrants{}, false
		}
		if approval != nil {
			if next.Private == nil {
				next.Private = make(map[string]directApproval)
			}
			next.Private[change.Peer] = *approval
		} else if _, pinned := current.Private[change.Peer]; pinned {
			// Removing encryption requires a separate revocation.
			return hostGrants{}, false
		}
		next.Peers[change.Peer] = *change.Grant
	case "revoke":
		if change.Grant != nil || approval != nil {
			return hostGrants{}, false
		}
		delete(next.Peers, change.Peer)
		delete(next.Private, change.Peer)
	default:
		return hostGrants{}, false
	}
	return next, safeApprovals(next, private)
}

// The control accept loop is the sole writer. A failed persistence or installation
// cannot leave an old, more permissive installation running.
func applyDirect(ctx context.Context, conn *net.UnixConn, live *mesh.Node, path string, current *hostGrants, private []string) string {
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(conn, limit+1))
	if err != nil || len(data) > limit || !utf8.Valid(data) {
		return "denied"
	}
	var change directChange
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&change) != nil || decoder.Decode(new(any)) != io.EOF {
		return "denied"
	}
	var approval *directApproval
	if change.Keys != nil {
		keys, err := loadDirectKeys(*change.Keys)
		if err != nil {
			return "denied"
		}
		pin := approveDirect(*change.Keys, keys)
		approval = &pin
	}
	next, ok := nextGrants(*current, change, approval, private)
	if !ok {
		return "denied"
	}
	if change.Grant != nil {
		bound, err := live.BindDirect(change.Peer, change.Service, *change.Grant)
		if err != nil {
			return "denied"
		}
		next.Peers[change.Peer] = bound
	}
	live.RevokeDirect(change.Peer, change.Service)
	saveErr := saveGrants(path, next)
	var revokeErr error
	if change.Action == "revoke" {
		// Keep local access revoked even when MeshD is unavailable.
		*current = next
		revokeErr = live.RevokePair(ctx, change.Peer, change.Service)
	}
	if saveErr != nil {
		return "storage_error"
	}
	if revokeErr != nil {
		return "mesh_revoke_error"
	}
	if change.Grant != nil && installDirect(ctx, live, next, change.Peer) != nil {
		// Preserve a prior private approval, never restore plaintext on failure.
		if _, pinned := current.Private[change.Peer]; !pinned {
			delete(current.Peers, change.Peer)
		}
		if saveGrants(path, *current) != nil {
			return "storage_error"
		}
		return "denied"
	}
	*current = next
	return "ok"
}

func localPeer(conn *net.UnixConn) (*unix.Ucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Ucred
	var sockErr error
	err = raw.Control(func(fd uintptr) { cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) })
	if err != nil || sockErr != nil || cred == nil || cred.Pid <= 0 || cred.Uid != uint32(os.Geteuid()) {
		return nil, errDirect
	}
	return cred, nil
}

// Match the connecting process to the listener of the configured local daemon.
// A same-UID program must not be able to supply a fabricated peer envelope.
func fromMeshD(ctx context.Context, conn *net.UnixConn, socket string) bool {
	remote, err := localPeer(conn)
	if err != nil {
		return false
	}
	info, err := os.Lstat(socket)
	if err != nil || info.Mode().Type() != os.ModeSocket || info.Mode().Perm()&0077 != 0 ||
		info.Sys().(*syscall.Stat_t).Uid != remote.Uid {
		return false
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	probe, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return false
	}
	defer probe.Close()
	daemon, err := localPeer(probe.(*net.UnixConn))
	return err == nil && daemon.Pid == remote.Pid
}

func directListener(path string) (*net.UnixListener, error) {
	// The directory lock excludes other Node processes, including during crash recovery.
	if info, err := os.Lstat(path); err == nil {
		if !privateObject(info, os.ModeSocket|0600) {
			return nil, errDirect
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func startDirect(parent context.Context, executor *shell.Server, cfg shell.Config, config, service, socket string) (func(), error) {
	if !directService.MatchString(service) || service == "bezhands-pair" || cfg.LocalAuthorityConfig != "" ||
		!trustedPath(config) || !filepath.IsAbs(socket) || filepath.Clean(socket) != socket || !trustedPath(filepath.Dir(socket)) {
		return nil, errDirect
	}
	dir := filepath.Join(config, "direct-mcp")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !privateObject(info, os.ModeDir|0700) || overlapsConfig(dir, socket) {
		return nil, errDirect
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		lock.Close()
		return nil, errDirect
	}
	live := mesh.AttachNodeWithSocket(executor, cfg, socket)
	path := filepath.Join(dir, "grants.json")
	private := []string{config, cfg.IdentityDir, cfg.MCPConfig, cfg.SpillDir, cfg.OutboxDir, cfg.AuditLog, cfg.CallJournal.Dir, socket}
	var control, requests *net.UnixListener
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(parent)
	stop := sync.OnceFunc(func() {
		cancel()
		if control != nil {
			control.Close()
		}
		if requests != nil {
			requests.Close()
		}
		live.Detach()
		wg.Wait()
		lock.Close()
	})
	ready := false
	defer func() {
		if !ready {
			stop()
		}
	}()
	grants, err := loadGrants(path, service)
	if err != nil {
		return nil, err
	}
	if !safeApprovals(grants, private) {
		return nil, errDirect
	}
	for peer, grant := range grants.Peers {
		// A missing or replaced child stays offline. Keep the control socket
		// available so the host can revoke or explicitly replace its approval.
		if grant.ManagedRef != "" && (grant.ConfigRevision == "" || live.ValidateDirect(peer, service, grant) != nil) {
			continue
		}
		if installDirect(ctx, live, grants, peer) != nil {
			return nil, errDirect
		}
	}
	control, err = directListener(filepath.Join(dir, "control.sock"))
	if err != nil {
		return nil, err
	}
	requests, err = directListener(filepath.Join(dir, "service.sock"))
	if err != nil {
		return nil, err
	}
	wg.Go(func() {
		for {
			conn, err := control.AcceptUnix()
			if err != nil {
				cancel()
				return
			}
			conn.SetDeadline(time.Now().Add(10 * time.Second))
			interrupt := context.AfterFunc(ctx, func() { conn.Close() })
			if _, err := localPeer(conn); err == nil && ctx.Err() == nil {
				io.WriteString(conn, applyDirect(ctx, conn, live, path, &grants, private))
			}
			interrupt()
			conn.Close()
		}
	})
	slots := make(chan struct{}, 32)
	wg.Go(func() {
		for {
			conn, err := requests.AcceptUnix()
			if err != nil {
				cancel()
				return
			}
			select {
			case slots <- struct{}{}:
				wg.Go(func() {
					defer func() { <-slots }()
					if !fromMeshD(ctx, conn, socket) {
						conn.Close()
						return
					}
					conn.SetReadDeadline(time.Now().Add(10 * time.Second))
					_ = live.ServePairedRequest(ctx, service, conn)
				})
			default:
				conn.Close()
			}
		}
	})
	ready = true
	context.AfterFunc(ctx, stop)
	return stop, nil
}
