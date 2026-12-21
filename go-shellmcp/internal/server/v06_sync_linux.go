package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

const rightsService = "bezhands-rights-v1"
const rightsFrameLimit = 128 << 10

var errRightsSync = errors.New("invalid private MeshD rights synchronization configuration or frame")

// SHELLMCP_V06_RIGHTS_SYNC names a private JSON file in IdentityDir. Map
// keys are exact lowercase MeshD node IDs. Pull requests only this server's
// rights. Export is a separate opt-in: a private JSON array of signed rights
// in IdentityDir, atomically replaceable while the recipient is offline.
type rightsSyncConfig struct {
	MeshDSocket     string                `json:"meshd_socket"`
	ServiceSocket   string                `json:"service_socket"`
	IntervalSeconds int                   `json:"interval_seconds"`
	Peers           map[string]rightsPeer `json:"peers"`
}

type rightsPeer struct {
	Pull      bool   `json:"pull"`
	Recipient string `json:"recipient"`
	Export    string `json:"export"`
}

type rightsRequest struct {
	Nonce string                 `json:"nonce"`
	Query authority.V06SyncQuery `json:"query"`
}

type rightsResponse struct {
	Nonce string                `json:"nonce"`
	Page  authority.V06SyncPage `json:"page"`
}

// Reject duplicate pins (including case aliases accepted by encoding/json)
// before decoding the local routing table or MeshD's peer assertion.
func uniqueRightsFields(d *json.Decoder, depth int) error {
	if depth > 10 {
		return errRightsSync
	}
	t, err := d.Token()
	if err != nil {
		return err
	}
	if t != json.Delim('{') && t != json.Delim('[') {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if t == json.Delim('{') {
			k, err := d.Token()
			key, ok := k.(string)
			if err != nil || !ok || strings.ToLower(key) != key || seen[key] {
				return errRightsSync
			}
			seen[key] = true
		}
		if err := uniqueRightsFields(d, depth+1); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func decodeRightsJSON(raw []byte, dst any) error {
	if uniqueRightsFields(json.NewDecoder(bytes.NewReader(raw)), 0) != nil {
		return errRightsSync
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		return errRightsSync
	}
	return nil
}

func (s *Server) rightsConfig() (rightsSyncConfig, error) {
	var c rightsSyncConfig
	var raw json.RawMessage
	if s.nativeRights == nil || readStandaloneAuthorityFile(s.cfg.IdentityDir, s.cfg.V06RightsSync, &raw) != nil || decodeRightsJSON(raw, &c) != nil ||
		len(c.Peers) == 0 || len(c.Peers) > 32 || c.IntervalSeconds < 1 || c.IntervalSeconds > 3600 || c.MeshDSocket == c.ServiceSocket {
		return c, errRightsSync
	}
	for _, path := range []string{c.MeshDSocket, c.ServiceSocket} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || !originalTrustedDir(filepath.Dir(path)) {
			return c, errRightsSync
		}
	}
	for id, p := range c.Peers {
		if _, err := originalPin(id); err != nil || (!p.Pull && p.Export == "") || (p.Export == "") != (p.Recipient == "") {
			return c, errRightsSync
		}
		if p.Export != "" {
			if filepath.Dir(p.Export) != s.cfg.IdentityDir || filepath.Clean(p.Export) != p.Export || !authority.ValidSyncRecipient(p.Recipient) {
				return c, errRightsSync
			}
		}
	}
	return c, nil
}

func (s *Server) serveWithRightsSync(parent context.Context) error {
	c, err := s.rightsConfig()
	if err != nil {
		return err
	}
	client, err := meshcore.New(c.MeshDSocket)
	if err != nil {
		return err
	}
	listener, err := listenPrivateMesh(c.ServiceSocket)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	var loops sync.WaitGroup
	results := make(chan error, 2)
	loops.Go(func() { results <- s.serveConfiguredExecutor(ctx) })
	loops.Go(func() { results <- s.serveRightsRequests(ctx, listener, c) })
	for id, p := range c.Peers {
		if p.Pull {
			loops.Go(func() { s.pullRightsLoop(ctx, client, c, id) })
		}
	}
	select {
	case err = <-results:
	case <-parent.Done():
	}
	cancel()
	listener.Close()
	loops.Wait()
	return err
}

func (s *Server) serveRightsRequests(ctx context.Context, ln *net.UnixListener, c rightsSyncConfig) error {
	var handlers sync.WaitGroup
	defer handlers.Wait()
	slots := make(chan struct{}, 8)
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
			handlers.Go(func() {
				defer func() { <-slots }()
				defer conn.Close()
				request, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				stop := context.AfterFunc(request, func() { conn.Close() })
				defer stop()
				if authenticateOriginalDaemon(request, conn, c.MeshDSocket) == nil {
					s.answerRightsRequest(conn, c)
				}
			})
		default:
			conn.Close()
		}
	}
}

func (s *Server) answerRightsRequest(conn *net.UnixConn, c rightsSyncConfig) {
	var env struct {
		Peer    string        `json:"peer"`
		Task    string        `json:"task_id"`
		Service string        `json:"service"`
		Body    rightsRequest `json:"body"`
	}
	raw, err := io.ReadAll(io.LimitReader(conn, rightsFrameLimit+1))
	if err != nil || len(raw) > rightsFrameLimit || decodeRightsJSON(raw, &env) != nil || env.Service != "" && env.Service != rightsService || env.Task != env.Body.Nonce {
		return
	}
	p, ok := c.Peers[env.Peer]
	if _, err := originalPin(env.Task); err != nil || !ok || p.Export == "" || p.Recipient != env.Body.Query.Recipient {
		return
	}
	var bundle []json.RawMessage
	if readPrivateAuthorityJSON(s.cfg.IdentityDir, p.Export, &bundle, authority.V06SyncBundleLimit) != nil || bundle == nil {
		return
	}
	page, err := s.nativeRights.SyncPage(p.Recipient, env.Body.Query, bundle)
	if err != nil {
		return
	}
	reply, err := json.Marshal(rightsResponse{Nonce: env.Task, Page: page})
	if err == nil && len(reply) <= rightsFrameLimit {
		_, _ = conn.Write(reply)
	}
}

// Active named-service contact runs immediately and repeats independently
// per peer. A stale presence list or a silent subject cannot suppress it.
func (s *Server) pullRightsLoop(ctx context.Context, client *meshcore.Client, c rightsSyncConfig, id string) {
	failed := false
	for ctx.Err() == nil {
		err := s.pullRights(ctx, client, c.MeshDSocket, id)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !failed {
			log.Printf("rights sync with %.12s failed: %v", id, err)
		}
		if err == nil && failed {
			log.Printf("rights sync with %.12s recovered", id)
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(c.IntervalSeconds) * time.Second):
		}
	}
}

func (s *Server) pullRights(ctx context.Context, client *meshcore.Client, socket, id string) error {
	if _, err := originalDaemon(ctx, socket); err != nil {
		return err
	}
	q, err := s.nativeRights.SyncQuery()
	if err != nil {
		return err
	}
	var result error
	for range authority.V06SyncMaxPages {
		var nonce [32]byte
		rand.Read(nonce[:])
		challenge := hex.EncodeToString(nonce[:])
		raw, err := client.Send(ctx, meshcore.SendRequest{Peer: id, Service: rightsService, TaskID: challenge, Body: rightsRequest{Nonce: challenge, Query: q}})
		if err != nil {
			return err
		}
		var reply rightsResponse
		if len(raw) > rightsFrameLimit || decodeRightsJSON(raw, &reply) != nil || reply.Nonce != challenge {
			return errRightsSync
		}
		after, err := s.nativeRights.ApplySyncPage(q, reply.Page)
		if after == "" && err != nil {
			return err
		}
		// A conflict for one subject must not starve later revocations.
		result = errors.Join(result, err)
		if !reply.Page.More {
			return result
		}
		q.After = after
	}
	return errRightsSync
}
