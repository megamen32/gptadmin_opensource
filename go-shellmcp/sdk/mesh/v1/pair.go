package mesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

// PairOffer carries host contact hints and requested access. Grants are separate.
type PairOffer struct {
	Addresses  []string `json:"addrs_hint,omitempty"`
	Tools      []string `json:"tools,omitempty"`
	ReadRoots  []string `json:"read_roots,omitempty"`
	WriteRoots []string `json:"write_roots,omitempty"`
}

func (o PairOffer) valid() bool {
	for _, hint := range o.Addresses {
		addr, err := netip.ParseAddrPort(hint)
		if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" || !addr.Addr().Unmap().IsGlobalUnicast() && !addr.Addr().IsLoopback() {
			return false
		}
	}
	if len(o.Tools) == 0 {
		return len(o.ReadRoots) == 0 && len(o.WriteRoots) == 0
	}
	for _, tool := range o.Tools {
		if !servicePath.MatchString("local/" + tool) {
			return false
		}
	}
	for _, roots := range [][]string{o.ReadRoots, o.WriteRoots} {
		for _, root := range roots {
			if !filepath.IsAbs(root) || filepath.Clean(root) != root || !utf8.ValidString(root) || strings.IndexFunc(root, unicode.IsControl) >= 0 {
				return false
			}
		}
	}
	return true
}

type invitation struct {
	Version int    `json:"version"`
	Host    string `json:"host"`
	Guest   string `json:"guest"`
	Target  string `json:"target"`
	Nonce   string `json:"nonce"`
	Expires int64  `json:"expires_ms"`
	*PairOffer
}

var peerID = regexp.MustCompile(`^[a-f0-9]{64}$`)
var servicePath = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}/[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var invalidPair = errors.New("invalid_or_expired_invitation")

type Connection struct {
	socket, service string
	inv             invitation
}

// Requested returns the request covered by the confirmation words, not a grant.
func (c Connection) Requested() PairOffer {
	if c.inv.PairOffer == nil {
		return PairOffer{}
	}
	return PairOffer{slices.Clone(c.inv.Addresses), slices.Clone(c.inv.Tools), slices.Clone(c.inv.ReadRoots), slices.Clone(c.inv.WriteRoots)}
}

// Each short compound encodes ten bits of the authenticated transcript.
func pairWords(ticket string) []string {
	first := strings.Fields("sun moon rain oak pine red blue gold sea star sand snow rock lake bird wind ice mist fire sky dawn hill moss wave fern ash rose clay pearl fox elm dusk")
	last := strings.Fields("light stone bloom leaf wood bank crest bell shore gate field point peak trail fall brook bird heart land tree wing cloud shell bridge mill horn spring path house port sail hill")
	sum := sha256.Sum256([]byte("bezhands/pair/v1\x00" + ticket))
	words := make([]string, 3)
	for i := range words {
		words[i] = first[sum[i*2]&31] + last[sum[i*2+1]&31]
	}
	return words
}

func identity(ctx context.Context, socket string) (*meshcore.Client, string, error) {
	client, err := meshcore.New(socket)
	if err != nil {
		return nil, "", errors.New("mesh_socket_required")
	}
	status, err := client.Status(ctx)
	var self string
	if err != nil || json.Unmarshal(status["node_id"], &self) != nil || !peerID.MatchString(self) {
		return nil, "", errors.New("mesh_identity_unavailable")
	}
	return client, self, nil
}

// Invite publishes a one-use ticket once the local pairing listener is ready.
func Invite(ctx context.Context, socket, target, guest, path string, ttl int, publish func(string, time.Time) error) ([]string, error) {
	return InviteWithOffer(ctx, socket, target, guest, path, ttl, PairOffer{}, publish)
}

// InviteWithOffer binds requested tools and host folders to the same one-use ticket.
func InviteWithOffer(ctx context.Context, socket, target, guest, path string, ttl int, offer PairOffer, publish func(string, time.Time) error) ([]string, error) {
	if !offer.valid() {
		return nil, invalidPair
	}
	_, self, err := identity(ctx, socket)
	if err != nil {
		return nil, err
	}
	if publish == nil || ttl < 1 || ttl > 86400 || !servicePath.MatchString(target) || !peerID.MatchString(guest) || guest == self || !filepath.IsAbs(path) {
		return nil, invalidPair
	}
	nonce, err := meshRequestID()
	if err != nil {
		return nil, err
	}
	expires := time.Now().Add(time.Duration(ttl) * time.Second)
	inv := invitation{1, self, guest, target, nonce, expires.UnixMilli(), &offer}
	raw, err := json.Marshal(inv)
	if err != nil {
		return nil, err
	}
	ticket := base64.RawURLEncoding.EncodeToString(raw)
	if len(ticket) > 2048 {
		return nil, invalidPair
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, errors.New("pair_socket_unavailable")
	}
	defer listener.Close()
	if err := os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	if err := listener.SetDeadline(expires); err != nil {
		return nil, err
	}
	if err := preparePair(ctx, socket, guest, inv, ticket); err != nil {
		return nil, err
	}
	if err := publish(ticket, expires); err != nil {
		return nil, err
	}
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return nil, invalidPair
		}
		accepted, err := acceptPair(conn, inv, ticket, expires)
		conn.Close()
		if err != nil {
			return nil, err
		}
		if accepted {
			return pairWords(ticket), nil
		}
	}
}

// Pair redeems a ticket without persisting it or changing the local roster.
func Pair(ctx context.Context, socket, ticket string) (Connection, []string, error) {
	if len(ticket) > 2048 {
		return Connection{}, nil, invalidPair
	}
	client, self, err := identity(ctx, socket)
	if err != nil {
		return Connection{}, nil, err
	}
	ticket = strings.TrimSpace(ticket)
	data, err := base64.RawURLEncoding.Strict().DecodeString(ticket)
	var inv invitation
	if err != nil || json.Unmarshal(data, &inv) != nil || (inv.PairOffer != nil && !inv.PairOffer.valid()) {
		return Connection{}, nil, invalidPair
	}
	if inv.Version != 1 || inv.Guest != self || inv.Host == self || !peerID.MatchString(inv.Host) || !peerID.MatchString(inv.Nonce) || !servicePath.MatchString(inv.Target) || inv.Expires <= time.Now().UnixMilli() {
		return Connection{}, nil, invalidPair
	}
	id, err := meshRequestID()
	if err != nil {
		return Connection{}, nil, err
	}
	if err := preparePair(ctx, socket, inv.Host, inv, ticket); err != nil {
		return Connection{}, nil, err
	}
	reply, err := client.Send(ctx, meshcore.SendRequest{Peer: inv.Host, Service: "bezhands-pair", TaskID: id, Body: ticket})
	var words []string
	if err != nil || json.Unmarshal(reply, &words) != nil || len(words) != 3 || strings.Join(words, " ") != strings.Join(pairWords(ticket), " ") || time.Now().UnixMilli() >= inv.Expires {
		return Connection{}, nil, invalidPair
	}
	_, service, _ := strings.Cut(inv.Target, "/")
	return Connection{socket, service, inv}, pairWords(ticket), nil
}

func acceptPair(conn net.Conn, inv invitation, ticket string, expires time.Time) (bool, error) {
	deadline := time.Now().Add(2 * time.Second)
	if expires.Before(deadline) {
		deadline = expires
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return false, err
	}
	var env struct {
		Peer string `json:"peer"`
		Body string `json:"body"`
	}
	data, err := io.ReadAll(io.LimitReader(conn, 4097))
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &env) != nil || env.Peer != inv.Guest || env.Body != ticket || time.Now().UnixMilli() >= inv.Expires {
		_, _ = io.WriteString(conn, "null")
		return false, nil
	}
	return true, json.NewEncoder(conn).Encode(pairWords(ticket))
}

// Save adds the connection to the CLI directory without replacing existing settings.
func (c Connection) Save(dir string) error {
	if c.service == "" {
		return invalidPair
	}
	inv, socket := c.inv, c.socket
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	path := "connections/" + inv.Target + ".json"
	if err := root.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]string{"mesh_socket": socket, "peer": inv.Host})
	if err != nil {
		return err
	}
	tmp := path + "." + inv.Nonce
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("pair_storage_unavailable")
	}
	defer root.Remove(tmp)
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.New("pair_storage_unavailable")
	}
	if err := root.Link(tmp, path); err != nil {
		info, statErr := root.Lstat(path)
		if statErr == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 && info.Size() == int64(len(raw)) {
			if current, e := root.ReadFile(path); e == nil && bytes.Equal(current, raw) {
				return nil
			}
		}
		return errors.New("connection_conflict")
	}
	return nil
}
