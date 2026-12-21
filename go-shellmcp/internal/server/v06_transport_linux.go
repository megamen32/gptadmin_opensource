package server

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func originalTrustedDir(dir string) bool {
	for path := dir; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return false
		}
		uid := info.Sys().(*syscall.Stat_t).Uid
		if uid != 0 && uid != uint32(os.Geteuid()) ||
			info.Mode().Perm()&0022 != 0 && (path == dir || info.Mode()&os.ModeSticky == 0) {
			return false
		}
		if path == "/" {
			return true
		}
	}
}

func originalPrivate(path string, kind os.FileMode) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().Type() == kind && info.Mode().Perm()&0077 == 0 &&
		info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func originalPeer(conn *net.UnixConn) (unix.Ucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return unix.Ucred{}, err
	}
	var cred *unix.Ucred
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil || sockErr != nil || cred == nil || cred.Pid <= 0 || cred.Uid != uint32(os.Geteuid()) {
		return unix.Ucred{}, errOriginalTransport
	}
	return *cred, nil
}

func originalDaemon(ctx context.Context, path string) (unix.Ucred, error) {
	if !originalTrustedDir(filepath.Dir(path)) || !originalPrivate(path, os.ModeSocket) {
		return unix.Ucred{}, errOriginalTransport
	}
	probe, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return unix.Ucred{}, err
	}
	defer probe.Close()
	return originalPeer(probe.(*net.UnixConn))
}

// UID alone cannot authenticate a forwarded Hub identity. Match the live
// daemon's PID as well, including after MeshD restarts.
func authenticateOriginalDaemon(ctx context.Context, conn *net.UnixConn, path string) error {
	peer, err := originalPeer(conn)
	if err != nil {
		return err
	}
	daemon, err := originalDaemon(ctx, path)
	if err != nil || peer != daemon {
		return errOriginalTransport
	}
	return nil
}

func openOriginalSocket(c OriginalTransportConfig) (*net.UnixListener, error) {
	dir := filepath.Dir(c.ServiceSocket)
	if !originalTrustedDir(dir) || !originalPrivate(dir, os.ModeDir) || !originalPrivate(c.Key, 0) ||
		!originalTrustedDir(filepath.Dir(c.MeshDSocket)) {
		return nil, errOriginalTransport
	}
	for _, path := range []string{c.Certificate, c.Key, c.HubCA} {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || !originalTrustedDir(filepath.Dir(path)) || info.Mode().Perm()&0022 != 0 {
			return nil, errOriginalTransport
		}
		uid := info.Sys().(*syscall.Stat_t).Uid
		if uid != 0 && uid != uint32(os.Geteuid()) {
			return nil, errOriginalTransport
		}
	}
	return listenPrivateMesh(c.ServiceSocket)
}

func listenPrivateMesh(path string) (*net.UnixListener, error) {
	if !originalTrustedDir(filepath.Dir(path)) || !originalPrivate(filepath.Dir(path), os.ModeDir) {
		return nil, errOriginalTransport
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
