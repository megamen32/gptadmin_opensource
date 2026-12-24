package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const fleetStreamTTL = 15 * time.Minute

func fileShellTarget(target string) string {
	return "shell:" + strings.TrimPrefix(target, "file:")
}

func (s *Server) localFileStream(target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fileShareExecutor != nil && s.localExecutors[fileShellTarget(target)] != nil
}

// fileStreamReachableLocked reports whether this Hub can open a byte stream to
// the executor. A client that only polls the command queue repeats its own
// stream capability, yet no route leads back to it.
func (s *Server) fileStreamReachableLocked(shellTarget string) bool {
	_, routed := s.nodePeerRouteLocked(shellTarget)
	return routed || s.nodeConns.get(shellTarget) != nil
}

func (s *Server) fleetStreamVersion(r *http.Request, target string) (int, error) {
	if s.localFileStream(target) {
		return 1, nil
	}
	shellTarget := fileShellTarget(target)
	s.mu.Lock()
	route, routed := s.nodePeerRouteLocked(shellTarget)
	agent := s.agents[shellTarget]
	meta := s.membershipRouteMeta[shellTarget]
	if agent != nil && meta == nil {
		meta = agent.Meta
	}
	version := intFromAny(meta["file_stream_version"])
	reachable := s.fileStreamReachableLocked(shellTarget)
	s.mu.Unlock()
	if !reachable {
		return 0, nil // the relay copies through the command queue instead
	}
	if version > 0 || !routed || route.NodeID != "" || r == nil {
		return version, nil
	}

	// Static peers have no membership catalog. Ask the same authenticated
	// peer route which executor capability the owner is advertising.
	result, status := s.forwardFilePeerCall(r, shellTarget, fleetTransferToolName, map[string]any{
		"action": "stream_capabilities", "target": target,
	})
	if status == http.StatusOK {
		return intFromAny(result["file_stream_version"]), nil
	}
	if firstString(result, "error") == "invalid fleet transfer arguments" || firstString(result, "error") == "unknown tool" {
		return 0, nil
	}
	return 0, errors.New("cannot negotiate stream capability with " + target)
}

func (s *Server) fleetStreamControl(r *http.Request, args map[string]any) (map[string]any, int) {
	if r == nil || !profileAllowsTool(r, fleetTransferToolName) {
		return fileShareFailure("fleet stream requires an authorized caller", http.StatusForbidden)
	}
	switch firstString(args, "action") {
	case "stream_capabilities":
		target, err := canonicalFleetFileTarget(firstString(args, "target"))
		if err != nil || !profileAllowsTarget(r, target) {
			return fileShareFailure("file target unavailable", http.StatusForbidden)
		}
		version := 0
		if s.localFileStream(target) {
			version = 1
		}
		return map[string]any{"file_stream_version": version}, http.StatusOK
	case "prepare_stream":
		share := mapValue(args["share"])
		if firstString(share, "action") != "download_url" || !s.localFileStream(firstString(share, "target")) {
			return fileShareFailure("node does not own the requested source", http.StatusForbidden)
		}
		share = cloneMap(share)
		share["hash"] = true
		share["ttl_seconds"] = int64(fleetStreamTTL / time.Second)
		return s.fileShareForTool(r, share, fleetTransferToolName)
	case "prepare_pull", "pull_stream":
		req := fleetTransferRequest{
			Source: firstString(args, "source"), Destination: firstString(args, "destination"),
			SourcePath: firstString(args, "source_path"), DestinationPath: firstString(args, "destination_path"),
			ResumeID:   firstString(args, "resume_id"),
			ApprovalID: firstString(args, "approval_id"),
		}
		prepare := firstString(args, "action") == "prepare_pull"
		if prepare == (req.ResumeID != "") {
			return fileShareFailure("invalid copy phase or resume ID", http.StatusBadRequest)
		}
		return s.pullFleetStream(r, req, mapValue(args["source_grant"]), prepare)
	default:
		return fileShareFailure("unknown fleet stream command", http.StatusBadRequest)
	}
}

func (s *Server) copyFleetStream(r *http.Request, req fleetTransferRequest) (map[string]any, int) {
	local := s.localFileStream(req.Destination)
	if req.ResumeID == "" {
		source, status := s.fileShareForTool(r, map[string]any{
			"action": "download_url", "target": req.Source, "path": req.SourcePath,
			"hash": true, "ttl_seconds": int64(fleetStreamTTL / time.Second),
		}, fleetTransferToolName)
		if status != http.StatusOK {
			return source, status
		}
		if local {
			return s.pullFleetStream(r, req, source, false)
		}
		prepared, status := s.forwardFilePeerCall(r, fileShellTarget(req.Destination), fleetTransferToolName, map[string]any{
			"action": "prepare_pull", "source": req.Source, "destination": req.Destination,
			"source_path": req.SourcePath, "destination_path": req.DestinationPath,
			"source_grant": source, "approval_id": req.ApprovalID,
		})
		if status != http.StatusOK || firstString(prepared, "status") != "ready" {
			return prepared, status
		}
		req.ResumeID = firstString(prepared, "resume_id")
	}
	if local {
		return s.pullFleetStream(r, req, nil, false)
	}
	result, status := s.forwardFilePeerCall(r, fileShellTarget(req.Destination), fleetTransferToolName, map[string]any{
		"action": "pull_stream", "source": req.Source, "destination": req.Destination,
		"source_path": req.SourcePath, "destination_path": req.DestinationPath, "resume_id": req.ResumeID,
	})
	if status >= http.StatusBadGateway && firstString(result, "resume_id") == "" {
		result["path"] = "node_stream"
		result["resume_id"] = req.ResumeID
		result["status"] = "interrupted"
		result["retryable"] = true
	}
	return result, status
}

func (s *Server) pullFleetStream(r *http.Request, req fleetTransferRequest, source map[string]any, prepareOnly bool) (map[string]any, int) {
	receipt := map[string]any{"path": "node_stream", "operation": fleetTransferToolName,
		"source": req.Source, "destination": req.Destination, "source_path": req.SourcePath, "destination_path": req.DestinationPath,
		"status": "failed", "verified": false}
	fail := func(message string, status int) (map[string]any, int) {
		receipt["error"] = message
		return receipt, status
	}
	for _, path := range []string{req.SourcePath, req.DestinationPath} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fail("clean absolute paths are required", http.StatusBadRequest)
		}
	}
	src, srcErr := canonicalFleetFileTarget(req.Source)
	dst, dstErr := canonicalFleetFileTarget(req.Destination)
	if srcErr != nil || dstErr != nil || src == dst || !s.localFileStream(dst) || !s.fleetTransferPairAllowed(src, dst) {
		return fail("file pair or destination executor unavailable", http.StatusForbidden)
	}
	read := map[string]any{"action": "download_begin", "path": req.SourcePath}
	write := map[string]any{"action": "upload_begin", "path": req.DestinationPath}
	if err := authorizeToolAction(r, src, "file_transfer", read); err != nil {
		return fail(err.Error(), http.StatusForbidden)
	}
	if err := authorizeToolAction(r, dst, "file_transfer", write); err != nil {
		return fail(err.Error(), http.StatusForbidden)
	}
	if err := s.authorizeMCPConnectionOwner(r, dst, "file_transfer", write); err != nil {
		return fail(err.Error(), http.StatusForbidden)
	}
	acl, err := filesystemACLForRequest(r, dst, "file_transfer", write)
	if err != nil {
		return fail(err.Error(), http.StatusForbidden)
	}
	bearer := r.Header.Get("Authorization")
	if bearer == "" {
		return fail("the original caller bearer is required", http.StatusUnauthorized)
	}
	identity := sha256Hex([]byte(bearer))
	owner := s.fileShareOwner(r)
	now := s.now()
	var grant fileShareGrant
	resumeID := req.ResumeID
	if req.ResumeID != "" {
		grant, err = s.fileShares.lookup(req.ResumeID, now)
		if err != nil || grant.Owner != owner || grant.SourceURL == "" || grant.Target != dst || grant.Path != req.DestinationPath || grant.CopySource != src || grant.CopySourcePath != req.SourcePath || grant.Credential != identity {
			return fail("copy resume ID is unavailable for this caller and path pair", http.StatusGone)
		}
	} else {
		size := int64FromAnyValue(source["size"])
		digest := firstString(source, "sha256")
		sourceURL := firstString(source, "url")
		if size < 0 || !validFleetTransferDigest(digest) || !s.trustedFleetSource(sourceURL) {
			return fail("source did not return a valid stream capability on an enrolled origin", http.StatusBadGateway)
		}
		if response, blocked := s.approvalGate(r, dst, "file_transfer", write, req.ApprovalID); blocked {
			return response, http.StatusPreconditionRequired
		}
		if response, blocked := s.boundedAutonomousGate(r, dst, "file_transfer", write); blocked {
			return response, http.StatusTooManyRequests
		}
		grant = fileShareGrant{Owner: owner, Target: dst, Path: req.DestinationPath, CopySource: src, CopySourcePath: req.SourcePath,
			SourceURL: sourceURL, Credential: identity, Digest: digest, Size: size, MaxSize: size, Expires: now.Add(fleetStreamTTL).Unix(), Upload: true}
		if acl != nil {
			grant.Roots = acl.WriteRoots
		}
		if _, _, err = s.fileShareExecutor.PrepareFileStream(grant.spec()); err != nil {
			return fail(err.Error(), http.StatusForbidden)
		}
		grant, resumeID, err = s.fileShares.issue(grant, now)
		if err != nil {
			return fail("cannot persist destination copy lease", http.StatusServiceUnavailable)
		}
	}
	if acl != nil {
		grant.Roots = acl.WriteRoots
	}
	receipt["resume_id"] = resumeID
	receipt["size"] = grant.Size
	receipt["sha256"] = grant.Digest
	if prepareOnly {
		receipt["status"] = "ready"
		receipt["received"] = 0
		return receipt, http.StatusOK
	}
	ctx, cancel := context.WithDeadline(r.Context(), time.Unix(grant.Expires, 0))
	defer cancel()
	if _, busy := s.fileShareActive.LoadOrStore(grant.ID, cancel); busy {
		return fail("copy already in progress", http.StatusConflict)
	}
	defer s.fileShareActive.Delete(grant.ID)
	releaseAuthAdmission(r)
	offset, digest, err := s.fileShareExecutor.PullFileStream(ctx, grant.spec(), func(ctx context.Context, offset, length int64) (io.ReadCloser, error) {
		return s.openFleetSource(ctx, bearer, grant, offset, length)
	})
	receipt["received"] = offset
	if err != nil {
		receipt["status"] = "interrupted"
		receipt["retryable"] = true
		receipt["error"] = err.Error()
		return receipt, http.StatusOK
	}
	if digest != grant.Digest || offset != grant.Size {
		return fail("destination digest or size differs", http.StatusBadGateway)
	}
	receipt["status"] = "completed"
	receipt["verified"] = true
	return receipt, http.StatusOK
}

func (s *Server) trustedFleetSource(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" ||
		u.RawPath != "" || !strings.HasPrefix(u.Path, fileSharePath) || strings.Contains(strings.TrimPrefix(u.Path, fileSharePath), "/") {
		return false
	}
	origin := u.Scheme + "://" + u.Host
	if origin == strings.TrimRight(firstNonEmpty(os.Getenv("HUB_PUBLIC_URL"), s.cfg.PublicOrigin), "/") ||
		origin == strings.TrimRight(s.memberWriterURL(), "/") {
		return true
	}
	return false
}

func (s *Server) openFleetSource(ctx context.Context, bearer string, grant fileShareGrant, offset, length int64) (io.ReadCloser, error) {
	if !s.trustedFleetSource(grant.SourceURL) {
		return nil, errors.New("source stream origin is no longer enrolled")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, grant.SourceURL, nil)
	if err != nil {
		return nil, errors.New("invalid source stream request")
	}
	request.Header.Set("Authorization", bearer)
	wantRange := fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	request.Header.Set("Range", wantRange)
	token := strings.TrimPrefix(request.URL.Path, fileSharePath)
	source, lookupErr := s.fileShares.lookup(token, s.now())
	var response *http.Response
	if lookupErr == nil {
		if source.Credential != grant.Credential || source.Target != grant.CopySource || source.Path != grant.CopySourcePath || source.Digest != grant.Digest || source.Upload {
			return nil, errors.New("source capability does not match the file pair")
		}
		if source.Upstream != "" {
			response, err = s.openPeerFileShare(request, source)
		} else {
			host, port, splitErr := net.SplitHostPort(s.cfg.Addr)
			if splitErr != nil {
				return nil, errors.New("local source listener unavailable")
			}
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			request.URL.Scheme = "http"
			request.URL.Host = net.JoinHostPort(host, port)
		}
	}
	if response == nil && err == nil {
		client := *s.nodePeerClient
		client.Timeout = 0
		if request.URL.Scheme == "https" && (request.URL.Scheme+"://"+request.URL.Host) == strings.TrimRight(s.memberWriterURL(), "/") {
			if transport := newNodeDialTransport(s.cfg.NodeWriterConnectTo); transport != nil {
				defer transport.CloseIdleConnections()
				client.Transport = transport
			}
		}
		response, err = client.Do(request)
	}
	if err != nil {
		return nil, errors.New("source stream unavailable")
	}
	expected := fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, grant.Size)
	if response.StatusCode != http.StatusPartialContent || response.Header.Get("Content-Range") != expected || response.ContentLength != length {
		response.Body.Close()
		return nil, fmt.Errorf("source returned HTTP %d or incorrect range", response.StatusCode)
	}
	return response.Body, nil
}
