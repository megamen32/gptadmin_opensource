package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

const fileShareToolName = "file_share"
const fileSharePath = "/_file-share/"

type fileShareExecutor interface {
	PrepareFileStream(shell.FileStreamSpec) (int64, int64, error)
	FileStreamDigest(shell.FileStreamSpec) (string, error)
	ServeFileStream(http.ResponseWriter, *http.Request, shell.FileStreamSpec)
	CloseFileStream(string)
	PullFileStream(context.Context, shell.FileStreamSpec, func(context.Context, int64, int64) (io.ReadCloser, error)) (int64, string, error)
}

func (s *Server) SetLocalFileShareExecutor(executor fileShareExecutor) {
	s.fileShareExecutor = executor
}

func fileShareToolDefinition() map[string]any {
	return map[string]any{"name": fileShareToolName,
		"description": "Share file access with a resumable HTTPS download link. Create, list or revoke links on enrolled targets. Supersedes FileShare. Use upload_url then run next_step (curl --upload-file ./report.bin URL) to push to file:node-44. Use download_url then run next_step (curl -fL -C - -o ./report.bin URL) to pull from file:node-100.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"action"}, "properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"create", "download_url", "upload_url", "list", "revoke"}},
			"target": map[string]any{"type": "string"}, "path": map[string]any{"type": "string"},
			"name": map[string]any{"type": "string"}, "id": map[string]any{"type": "string"},
			"ttl_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400},
			"max_size":    map[string]any{"type": "integer", "minimum": 0},
			"hash":        map[string]any{"type": "boolean", "description": "Compute the download source SHA-256 on its owning node."},
			"single_use":  map[string]any{"type": "boolean"}, "overwrite": map[string]any{"type": "boolean"},
		}},
	}
}

type fileShareRequest struct {
	Action     string `json:"action"`
	Target     string `json:"target"`
	Path       string `json:"path"`
	Name       string `json:"name"`
	ID         string `json:"id"`
	TTL        int64  `json:"ttl_seconds"`
	MaxSize    *int64 `json:"max_size"`
	Overwrite  bool   `json:"overwrite"`
	SingleUse  bool   `json:"single_use"`
	ApprovalID string `json:"approval_id"`
	Hash       bool   `json:"hash"`
}

func (g fileShareGrant) spec() shell.FileStreamSpec {
	return shell.FileStreamSpec{ID: g.ID, Path: g.Path, Roots: g.Roots, Size: g.Size, Mtime: g.Mtime, MaxSize: g.MaxSize,
		Expires: time.Unix(g.Expires, 0), Upload: g.Upload, Overwrite: g.Overwrite, SHA256: g.Digest, OwnerClass: g.OwnerClass}
}

func fileShareFailure(detail string, status int) (map[string]any, int) {
	return map[string]any{"status": "failed", "error": detail}, status
}

func (s *Server) fileShareOwner(r *http.Request) string {
	owner := s.actorForRequest(r)
	if caller := taskCallerFromRequest(r); caller != nil {
		owner = sha256Hex([]byte(caller.ClientID + "\x00" + caller.TokenID + "\x00" + caller.Subject + "\x00" + caller.ProfileID))
	}
	return owner
}

func (s *Server) fileShareForRequest(r *http.Request, args map[string]any) (map[string]any, int) {
	return s.fileShareForTool(r, args, fileShareToolName)
}

func (s *Server) fileShareForTool(r *http.Request, args map[string]any, tool string) (map[string]any, int) {
	if r == nil || !profileAllowsTool(r, tool) {
		return fileShareFailure("file_share requires an authorized caller", http.StatusForbidden)
	}
	raw, err := json.Marshal(args)
	var req fileShareRequest
	if err != nil || json.Unmarshal(raw, &req) != nil {
		return fileShareFailure("invalid file_share arguments", http.StatusBadRequest)
	}
	owner := s.fileShareOwner(r)
	now := s.now()
	switch req.Action {
	case "list":
		grants, err := s.fileShares.list(owner, now)
		if err != nil {
			return fileShareFailure("file share storage unavailable", http.StatusServiceUnavailable)
		}
		return map[string]any{"shares": grants}, http.StatusOK
	case "revoke":
		if req.ID == "" {
			return fileShareFailure("id is required", http.StatusBadRequest)
		}
		grant, err := s.fileShares.withdraw(owner, req.ID)
		if err != nil {
			return fileShareFailure("file share storage unavailable", http.StatusServiceUnavailable)
		}
		if grant.ID != "" {
			if cancel, ok := s.fileShareActive.Load(grant.ID); ok {
				cancel.(context.CancelFunc)()
			}
			if grant.Upload && grant.Upstream == "" && s.fileShareExecutor != nil {
				s.fileShareExecutor.CloseFileStream(grant.ID)
			}
		}
		return map[string]any{"id": req.ID, "status": "revoked"}, http.StatusOK
	case "create", "download_url", "upload_url":
	default:
		return fileShareFailure("unknown file_share action", http.StatusBadRequest)
	}
	target, err := canonicalFleetFileTarget(req.Target)
	if err != nil || !filepath.IsAbs(req.Path) || filepath.Clean(req.Path) != req.Path {
		return fileShareFailure("a canonical file target and clean absolute path are required", http.StatusBadRequest)
	}
	if req.Name == "" {
		req.Name = filepath.Base(req.Path)
	}
	if req.Name == "." || req.Name == ".." || strings.ContainsAny(req.Name, "/\\\r\n\x00") {
		return fileShareFailure("name must be a single filename", http.StatusBadRequest)
	}
	if req.TTL == 0 {
		req.TTL = 3600
		if req.Action == "create" {
			req.TTL = 86400
		}
	}
	if req.TTL < 1 || req.TTL > 86400 || (req.MaxSize != nil && *req.MaxSize < 0) {
		return fileShareFailure("invalid ttl_seconds or max_size", http.StatusBadRequest)
	}
	origin := strings.TrimRight(firstNonEmpty(os.Getenv("HUB_PUBLIC_URL"), s.cfg.PublicOrigin), "/")
	base, err := url.Parse(origin)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return fileShareFailure("configure an HTTPS HUB_PUBLIC_URL or PUBLIC_ORIGIN", http.StatusServiceUnavailable)
	}
	upload := req.Action == "upload_url"
	action := "download_begin"
	if upload {
		action = "upload_begin"
		if req.Overwrite {
			action = "upload_replace"
		}
	}
	fileArgs := map[string]any{"action": action, "path": req.Path}
	if err := authorizeToolAction(r, target, "file_transfer", fileArgs); err != nil {
		return fileShareFailure(err.Error(), http.StatusForbidden)
	}
	if err := s.authorizeMCPConnectionOwner(r, target, "file_transfer", fileArgs); err != nil {
		return fileShareFailure(err.Error(), http.StatusForbidden)
	}
	if response, blocked := s.approvalGate(r, target, "file_transfer", fileArgs, req.ApprovalID); blocked {
		return response, http.StatusPreconditionRequired
	}
	if response, blocked := s.boundedAutonomousGate(r, target, "file_transfer", fileArgs); blocked {
		return response, http.StatusTooManyRequests
	}
	shellTarget := "shell:" + strings.TrimPrefix(target, "file:")
	s.mu.Lock()
	local := s.localExecutors[shellTarget] != nil
	s.mu.Unlock()
	grant := fileShareGrant{Owner: owner, Target: target, Path: req.Path, Name: req.Name, MaxSize: -1, Expires: now.Add(time.Duration(req.TTL) * time.Second).Unix(), Upload: upload, Overwrite: req.Overwrite, SingleUse: req.SingleUse}
	if tool == fleetTransferToolName {
		bearer := r.Header.Get("Authorization")
		if bearer == "" || upload || req.Action != "download_url" {
			return fileShareFailure("fleet source requires an authenticated download", http.StatusForbidden)
		}
		grant.Credential = sha256Hex([]byte(bearer))
	}
	if req.MaxSize != nil {
		grant.MaxSize = *req.MaxSize
	}
	var digest any
	if local && s.fileShareExecutor != nil {
		acl, err := filesystemACLForRequest(r, target, "file_transfer", fileArgs)
		if err != nil {
			return fileShareFailure(err.Error(), http.StatusForbidden)
		}
		if acl != nil {
			grant.Roots = acl.ReadRoots
			if upload {
				grant.Roots = acl.WriteRoots
			}
		}
		if acl == nil {
			// Shell parity: a caller authorized for unrestricted shell on this
			// machine streams files without a filesystem policy; the executor
			// runs the stream under the OS permissions alone.
			grant.OwnerClass = true
		}
		grant.Size, grant.Mtime, err = s.fileShareExecutor.PrepareFileStream(grant.spec())
		if err != nil {
			return fileShareFailure(err.Error(), http.StatusForbidden)
		}
		if req.Hash && !grant.Upload {
			value, err := s.fileShareExecutor.FileStreamDigest(grant.spec())
			if err != nil {
				return fileShareFailure(err.Error(), http.StatusConflict)
			}
			digest = value
		}
	} else {
		peerArgs := args
		if tool == fleetTransferToolName {
			peerArgs = map[string]any{"action": "prepare_stream", "share": args}
		}
		receipt, status := s.forwardFilePeerCall(r, shellTarget, tool, peerArgs)
		if status != http.StatusOK {
			return receipt, status
		}
		remote, err := url.Parse(firstString(receipt, "url"))
		if err != nil || !strings.HasPrefix(remote.Path, fileSharePath) {
			return fileShareFailure("peer did not return a stream capability", http.StatusBadGateway)
		}
		grant.Upstream = strings.TrimPrefix(remote.Path, fileSharePath)
		grant.Size = int64FromAnyValue(receipt["size"])
		digest = receipt["sha256"]
	}
	if tool == fleetTransferToolName {
		grant.Digest, _ = digest.(string)
	}
	grant, token, err := s.fileShares.issue(grant, now)
	if err != nil {
		return fileShareFailure("file share storage unavailable", http.StatusServiceUnavailable)
	}
	link := origin + fileSharePath + token
	return map[string]any{"id": grant.ID, "url": link, "expires_at": time.Unix(grant.Expires, 0).UTC(), "size": grant.Size, "sha256": digest, "next_step": fileShareNextStep(grant, link)}, http.StatusOK
}

// fileStreamUnavailable tells the caller what still works for this target.
func (s *Server) fileStreamUnavailable(target string) string {
	s.mu.Lock()
	queueOnly := s.agents[target] != nil && !s.fileStreamReachableLocked(target)
	s.mu.Unlock()
	if !queueOnly {
		return "file stream executor unavailable"
	}
	name := strings.TrimPrefix(target, "shell:")
	return "file:" + name + " is connected through the command queue only and cannot serve a link; copy with fleet_transfer, or use the file target of its enrolled node"
}

func (s *Server) forwardFilePeerCall(r *http.Request, target, tool string, args map[string]any) (map[string]any, int) {
	params := map[string]any{"name": tool, "arguments": args}
	if isMCP20260728Request(r, nil) {
		params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": mcpProtocolVersion, "io.modelcontextprotocol/clientInfo": map[string]any{"name": "gptadmin-hub", "version": BuildVersion}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	request := r.Clone(r.Context())
	request.Header = r.Header.Clone()
	request.Header.Set("Mcp-Method", "tools/call")
	request.Header.Set("Mcp-Name", tool)
	peer := httptest.NewRecorder()
	if !s.forwardNodePeerRequest(peer, request, target, body, "/mcp") {
		return fileShareFailure(s.fileStreamUnavailable(target), http.StatusServiceUnavailable)
	}
	var envelope struct {
		Result struct {
			Content map[string]any `json:"structuredContent"`
			IsError bool
		}
	}
	if err := json.Unmarshal(peer.Body.Bytes(), &envelope); err != nil {
		return fileShareFailure("peer returned an invalid file share receipt", http.StatusBadGateway)
	}
	receipt := envelope.Result.Content
	if receipt == nil || envelope.Result.IsError || firstString(receipt, "status") == "failed" {
		if receipt == nil {
			return fileShareFailure("peer refused file share", http.StatusBadGateway)
		}
		return receipt, http.StatusForbidden
	}
	return receipt, http.StatusOK
}

func (s *Server) httpFileShare(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	token := strings.TrimPrefix(r.URL.Path, fileSharePath)
	grant, err := s.fileShares.lookup(token, s.now())
	if errors.Is(err, errFileShareGone) {
		http.Error(w, "file share unavailable", http.StatusGone)
		return
	}
	if err != nil {
		http.Error(w, "file share storage unavailable", http.StatusServiceUnavailable)
		return
	}
	if grant.CopySource != "" || grant.Credential != "" && subtle.ConstantTimeCompare([]byte(grant.Credential), []byte(sha256Hex([]byte(r.Header.Get("Authorization"))))) != 1 {
		http.Error(w, "file share unavailable", http.StatusGone)
		return
	}
	if r.Method != http.MethodHead && (grant.Upload && r.Method != http.MethodPut || !grant.Upload && r.Method != http.MethodGet) {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	active, cancel := context.WithDeadline(r.Context(), time.Unix(grant.Expires, 0))
	defer cancel()
	r = r.WithContext(active)
	if grant.SingleUse || grant.Upload {
		if _, busy := s.fileShareActive.LoadOrStore(grant.ID, cancel); busy {
			http.Error(w, "file share already in use", http.StatusConflict)
			return
		}
		defer s.fileShareActive.Delete(grant.ID)
		if _, err := s.fileShares.lookup(token, s.now()); err != nil {
			http.Error(w, "file share unavailable", http.StatusGone)
			return
		}
	}
	if grant.Upload {
		controller := http.NewResponseController(w)
		stop := context.AfterFunc(active, func() { _ = controller.SetReadDeadline(time.Now()) })
		defer stop()
	}
	response := &fileShareResponse{ResponseWriter: w, ctx: active}
	if !grant.Upload {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": grant.Name}))
	}
	if grant.Upstream != "" {
		s.proxyFileShare(response, r, grant)
	} else if s.fileShareExecutor != nil {
		s.fileShareExecutor.ServeFileStream(response, r, grant.spec())
	} else {
		http.Error(w, "executor unavailable", http.StatusServiceUnavailable)
		return
	}
	if (grant.Upload && response.status == http.StatusCreated) ||
		(grant.SingleUse && r.Method == http.MethodGet && response.completeDownload(grant.Size)) {
		_ = s.fileShares.revoke(grant.Owner, grant.ID)
		if grant.Upload && grant.Upstream == "" {
			s.fileShareExecutor.CloseFileStream(grant.ID)
		}
	}
}

type fileShareResponse struct {
	http.ResponseWriter
	ctx     context.Context
	status  int
	written int64
}

func (w *fileShareResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *fileShareResponse) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	w.written += int64(n)
	return n, err
}

func (w *fileShareResponse) completeDownload(size int64) bool {
	if w.status == http.StatusOK {
		return w.written == size
	}
	if w.status != http.StatusPartialContent {
		return false
	}
	length, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
	if err != nil || length != w.written {
		return false
	}
	return strings.HasSuffix(w.Header().Get("Content-Range"), fmt.Sprintf("-%d/%d", size-1, size))
}

func (s *Server) proxyFileShare(w http.ResponseWriter, r *http.Request, g fileShareGrant) {
	response, err := s.openPeerFileShare(r, g)
	if err != nil {
		http.Error(w, "file stream peer unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified", "Upload-Offset"} {
		if value := response.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	if _, err := io.Copy(w, response.Body); err != nil && r.Context().Err() == nil {
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) openPeerFileShare(r *http.Request, g fileShareGrant) (*http.Response, error) {
	target := "shell:" + strings.TrimPrefix(g.Target, "file:")
	s.mu.Lock()
	route, ok := s.nodePeerRouteLocked(target)
	client := s.nodePeerClient
	if ok && route.ConnectTo != "" {
		client = s.nodePeerPinnedClients[route]
		if client == nil {
			client = newPinnedNodePeerClient(s.cfg.DefaultTimeout+10*time.Second, route)
			s.nodePeerPinnedClients[route] = client
		}
	}
	s.mu.Unlock()
	owner := s.nodeConns.get(target)
	if owner == nil && (!ok || route.OutboundWS) {
		return nil, errors.New("file stream route unavailable")
	}
	origin := route.URL
	if owner != nil {
		origin = "http://file-stream.internal"
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, origin+fileSharePath+url.PathEscape(g.Upstream), r.Body)
	if err != nil {
		return nil, err
	}
	request.ContentLength = r.ContentLength
	if g.Credential != "" {
		request.Header.Set("Authorization", r.Header.Get("Authorization"))
	}
	for _, name := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "Content-Range"} {
		if value := r.Header.Get(name); value != "" {
			request.Header.Set(name, value)
		}
	}
	streamClient := *client
	streamClient.Timeout = 0
	if owner != nil {
		streamClient.Transport = s.fileShareTransport(request, owner)
	}
	return streamClient.Do(request)
}

func fileShareDiscoveryQuery(query string) bool {
	switch strings.ToLower(strings.TrimSpace(query)) {
	case "files", "download link", "share file", "upload file", "file share":
		return true
	default:
		return false
	}
}
