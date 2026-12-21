//go:build !linux

package server

import (
	"context"
	"errors"
	"net"
)

func openOriginalSocket(OriginalTransportConfig) (*net.UnixListener, error) {
	return nil, errors.New("original transport requires Linux MeshD peer credentials")
}

func authenticateOriginalDaemon(context.Context, *net.UnixConn, string) error {
	return errOriginalTransport
}

func (s *Server) serveWithRightsSync(context.Context) error {
	return errors.New("rights synchronization requires Linux MeshD peer credentials")
}
