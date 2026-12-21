package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	mesh "github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1"
	"golang.org/x/sys/unix"
)

func readDirectPEM(path, kind string) ([]byte, error) {
	if filepath.Clean(path) != path || !trustedPath(filepath.Dir(path)) {
		return nil, errDirect
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, errDirect
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 ||
		!(privateObject(info, 0600) || kind == "PUBLIC KEY" && privateObject(info, 0644)) {
		return nil, errDirect
	}
	const limit = 4096
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit || bytes.Count(data, []byte("-----BEGIN ")) != 1 || !bytes.HasPrefix(data, []byte("-----BEGIN ")) {
		return nil, errDirect
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != kind || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errDirect
	}
	return block.Bytes, nil
}

func loadDirectKeys(files directKeyFiles) (mesh.DirectKeys, error) {
	local, err := readDirectPEM(files.Private, "PRIVATE KEY")
	if err != nil {
		return mesh.DirectKeys{}, errDirect
	}
	peer, err := readDirectPEM(files.Peer, "PUBLIC KEY")
	if err != nil {
		return mesh.DirectKeys{}, errDirect
	}
	return parseDirectKeys(local, peer)
}

func parseDirectKeys(local, peer []byte) (mesh.DirectKeys, error) {
	priv, err := x509.ParsePKCS8PrivateKey(local)
	sk, ok := priv.(*ecdsa.PrivateKey)
	if err != nil || !ok || sk.Curve != elliptic.P256() {
		return mesh.DirectKeys{}, errDirect
	}
	pub, err := x509.ParsePKIXPublicKey(peer)
	pk, ok := pub.(*ecdsa.PublicKey)
	if err != nil || !ok || pk.Curve != elliptic.P256() {
		return mesh.DirectKeys{}, errDirect
	}
	secret, err := sk.ECDH()
	pin, pinErr := pk.ECDH()
	if err != nil || pinErr != nil || secret.PublicKey().Equal(pin) {
		return mesh.DirectKeys{}, errDirect
	}
	return mesh.DirectKeys{LocalPrivate: secret, PeerPublic: pin}, nil
}

// A replaced file must not silently change either identity on restart.
type directApproval struct {
	Files directKeyFiles `json:"files"`
	Local string         `json:"local_public"`
	Peer  string         `json:"peer_public"`
}

func approveDirect(files directKeyFiles, keys mesh.DirectKeys) directApproval {
	public := func(k *ecdh.PublicKey) string { return hex.EncodeToString(k.Bytes()) }
	return directApproval{files, public(keys.LocalPrivate.PublicKey()), public(keys.PeerPublic)}
}

func installDirect(ctx context.Context, live *mesh.Node, grants hostGrants, peer string) error {
	grant := grants.Peers[peer]
	approval, private := grants.Private[peer]
	if !private {
		return live.GrantDirect(peer, grants.Service, grant)
	}
	keys, err := loadDirectKeys(approval.Files)
	if err != nil || approveDirect(approval.Files, keys) != approval {
		return errDirect
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return live.GrantPrivateDirect(ctx, peer, grants.Service, grant, keys)
}
