package mesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

type pairControl struct {
	Peer      string   `json:"peer"`
	Service   string   `json:"service"`
	Digest    string   `json:"ticket_sha256,omitempty"`
	Expires   int64    `json:"expires_ms,omitempty"`
	Addresses []string `json:"addrs_hint,omitempty"`
}

// MeshD reserves every handshake once, including between roster members.
func preparePair(ctx context.Context, socket, peer string, inv invitation, ticket string) error {
	_, service, _ := strings.Cut(inv.Target, "/")
	if service == "bezhands-pair" {
		return invalidPair
	}
	sum := sha256.Sum256([]byte(ticket))
	deadline := time.UnixMilli(inv.Expires)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	control := pairControl{Peer: peer, Service: service, Digest: hex.EncodeToString(sum[:]), Expires: inv.Expires}
	if peer == inv.Host && inv.PairOffer != nil {
		control.Addresses = inv.Addresses
	}
	if err := postPairControl(ctx, socket, "/v1/pair/prepare", control); err != nil || ctx.Err() != nil {
		return invalidPair
	}
	return nil
}

// RevokePair removes transport permission only on explicit host revocation.
// Grant replacement also calls RevokeDirect, but must keep its transport.
func (n *Node) RevokePair(ctx context.Context, peer, service string) error {
	if !peerID.MatchString(peer) || !servicePath.MatchString("local/"+service) || service == "bezhands-pair" {
		return invalidPair
	}
	return postPairControl(ctx, n.socket, "/v1/pair/revoke", pairControl{Peer: peer, Service: service})
}

func postPairControl(ctx context.Context, socket, path string, control pairControl) error {
	if !filepath.IsAbs(socket) {
		return errors.New("mesh_socket_required")
	}
	body, err := json.Marshal(control)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mesh-core"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var result struct {
		OK bool `json:"ok"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if resp.StatusCode != http.StatusOK || err != nil || len(data) > 4096 || json.Unmarshal(data, &result) != nil || !result.OK {
		return errors.New("mesh_pair_control_failed")
	}
	return nil
}
