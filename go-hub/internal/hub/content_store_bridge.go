package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fastschema/qjs"
)

// contentMaxSourceBytes is the largest single source the content store keeps.
// It is also the largest result the executor can store instead of returning.
const contentMaxSourceBytes = 64 << 20

var defaultExecContentLimits = ContentLimits{MaxSourceBytes: contentMaxSourceBytes, MaxTotalBytes: 256 << 20, MaxSources: 1000, TTL: 24 * time.Hour}

func (s *Server) contentStoreForExec() (*ContentStore, error) {
	s.contentMu.Lock()
	defer s.contentMu.Unlock()
	if s.contentStore != nil {
		return s.contentStore, nil
	}
	path := ":memory:"
	if strings.TrimSpace(s.cfg.ConfigDir) != "" {
		if err := os.MkdirAll(s.cfg.ConfigDir, 0700); err != nil {
			return nil, err
		}
		path = filepath.Join(s.cfg.ConfigDir, "exec-content.sqlite")
		if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			return nil, errors.New("content store path is not a regular file")
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err = f.Close(); err != nil {
			return nil, err
		}
		if err = os.Chmod(path, 0600); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	limits := ContentLimits{MaxSourceBytes: int64(s.hubSettingIntLocked("content_source_max_bytes")), MaxTotalBytes: int64(s.hubSettingIntLocked("content_total_max_bytes")), MaxSources: s.hubSettingIntLocked("content_max_sources"), TTL: time.Duration(s.hubSettingIntLocked("content_ttl_seconds")) * time.Second}
	s.mu.Unlock()
	store, err := OpenContentStore(path, limits)
	if err != nil {
		return nil, err
	}
	if path != ":memory:" {
		if err := os.Chmod(path, 0600); err != nil {
			store.Close()
			return nil, err
		}
	}
	if g := s.receiptCopyGeneration(); g != "" {
		if _, err = store.db.Exec("ALTER TABLE content_sources ADD COLUMN standby_generation TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			store.Close()
			return nil, err
		}
		store.standby = &contentCopyHooks{generation: g, owner: s.quorumNode.Status().NodeID, put: s.sendContentCopy}
	}
	store.ownerID = s.localReadbackOwnerID
	s.contentStore = store
	s.mu.Lock()
	s.contentEffectiveLimits = &limits
	s.mu.Unlock()
	return store, nil
}

func (b *codeModeBridge) indexContent(text, name, origin, format string) (map[string]any, error) {
	return b.saveContent(text, name, origin, format, true, true)
}

// saveContent stores one result.
//
// eager builds the search index right away. complete records whether the
// stored bytes are the whole result; it is false only for a source that the
// caller explicitly agreed to store as a part.
func (b *codeModeBridge) saveContent(text, name, origin, format string, eager, complete bool) (map[string]any, error) {
	principal := operationPrincipal(b.request)
	if principal == "" {
		return nil, errors.New("authenticated principal required")
	}
	if len([]rune(name)) > 128 {
		name = string([]rune(name)[:128])
	}
	if len(origin) > 384 {
		return nil, errors.New("content origin is too long")
	}
	store, err := b.server.contentStoreForExec()
	if err != nil {
		return nil, err
	}
	var source ContentSource
	switch {
	case eager && complete:
		source, err = store.IndexFormatted(principal, name, origin, format, text)
	case eager:
		source, err = store.IndexIncompleteFormatted(principal, name, origin, format, text)
	case complete:
		source, err = store.SaveFormatted(principal, name, origin, format, text)
	default:
		source, err = store.SaveIncompleteFormatted(principal, name, origin, format, text)
	}
	if err != nil {
		return nil, err
	}
	return contentSourceMap(source), nil
}

func contentSourceMap(x ContentSource) map[string]any {
	origin := contentOriginDescription(x.Origin)
	meta := mapValue(redactPublicMetadata(map[string]any{"source": x.ID, "name": x.Name, "origin": origin, "format": x.Format, "bytes": x.Bytes, "chunks": x.Chunks, "indexed": x.Indexed, "complete": x.Complete, "created_at": x.CreatedAt.UTC().Format(time.RFC3339), "expires_at": x.ExpiresAt.UTC().Format(time.RFC3339)}))
	if x.Durability != "" {
		meta["durability"] = x.Durability
	}
	return meta
}

// contentSourceStatusMap describes one stored source, including whether its
// search index has been built yet and how many index rows it owns. It is the
// observable proof that saving does not index and that the first search does.
func contentSourceStatusMap(s *ContentStore, principal string, x ContentSource) map[string]any {
	out := contentSourceMap(x)
	indexedRows := 0
	if s != nil {
		if rows, err := s.SearchIndexRows(principal, x.ID); err == nil {
			indexedRows = rows
		}
	}
	out["indexed_rows"] = indexedRows
	return out
}

func normalizeCodeModeFileEditor(raw any) any {
	value := mapValue(raw)
	if _, ok := value["text"].(string); ok && truthy(value["text_exact"]) {
		return raw
	}
	if firstString(value, "action") != "view" && firstString(value, "action") != "create" {
		return raw
	}
	view, ok := value["view"].(string)
	if !ok {
		return raw
	}
	if intFromAny(value["line_count"]) == 0 {
		value["text"], value["line_ids"], value["bytes"] = "", []any{}, 0
		return value
	}
	lines := strings.Split(view, "\n")
	ids := make([]any, 0, len(lines))
	textLines := make([]string, 0, len(lines))
	for _, line := range lines {
		sep := strings.IndexByte(line, '|')
		if sep > 0 && validFileLineID(line[:sep]) {
			ids = append(ids, line[:sep])
			textLines = append(textLines, line[sep+1:])
		} else {
			textLines = append(textLines, line)
		}
	}
	plain := strings.Join(textLines, "\n")
	value = cloneMap(value)
	value["text"], value["line_ids"], value["bytes"] = plain, ids, len([]byte(plain))
	value["text_exact"] = false // Legacy annotated views do not preserve original newline bytes.
	return value
}

func validFileLineID(id string) bool {
	colon := strings.IndexByte(id, ':')
	if colon < 1 || len(id)-colon != 5 {
		return false
	}
	for _, r := range id[:colon] {
		if r < '0' || r > '9' {
			return false
		}
	}
	for _, r := range id[colon+1:] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func contentTextForIndex(value any, target, tool, selector string) (string, string, bool, error) {
	if selector == "json" {
		data, err := json.Marshal(value)
		return string(data), "json", false, err
	}
	m := mapValue(value)
	if selector != "" {
		if selector == "file-text" {
			selector = "text"
		}
		if v, ok := m[selector].(string); ok {
			if strings.HasPrefix(target, "file:") && tool == "file_editor" && selector == "text" {
				return v, "file-text", truthy(m["truncated"]), nil
			}
			return v, selector, truthy(m["truncated"]) || truthy(m["_spilled"]) || (selector == "stdout" && intFromAny(m["stdout_bytes"]) > len([]byte(v))), nil
		}
		return "", "", false, fmt.Errorf("selected text field %q is unavailable", selector)
	}
	if strings.HasPrefix(target, "file:") && tool == "file_editor" {
		text, ok := m["text"].(string)
		if !ok {
			return "", "", false, errors.New("file tool did not return a complete normalised text view")
		}
		return text, "file-text", truthy(m["truncated"]), nil
	}
	if strings.HasPrefix(target, "shell:") && tool == "shell_exec" {
		text, _ := m["stdout"].(string)
		partial := truthy(m["_spilled"]) || intFromAny(m["stdout_bytes"]) > len([]byte(text))
		return text, "stdout", partial, nil
	}
	if text, ok := value.(string); ok {
		return text, "text", false, nil
	}
	if text, ok := m["text"].(string); ok {
		return text, "text", truthy(m["truncated"]), nil
	}
	if rows, ok := m["content"].([]any); ok {
		parts := []string{}
		for _, row := range rows {
			block := mapValue(row)
			if firstString(block, "type") == "text" {
				if text, ok := block["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n"), "content-text", false, nil
		}
	}
	data, err := json.Marshal(value)
	return string(data), "json", false, err
}

func isChildMCPTarget(s *Server, target string, r *http.Request) bool {
	s.mu.Lock()
	child, ok := s.exposedAgentByIDLocked(target)
	s.mu.Unlock()
	return ok && isChildMCPAgent(child)
}

func (b *codeModeBridge) contentOriginAllowed(target, tool string) bool {
	if target == "" || tool == "" || authorizeToolCall(b.request, target, tool) != nil {
		return false
	}
	if err := b.server.authorizeMCPConnectionOwner(b.request, target, tool, map[string]any{}); err != nil {
		return false
	}
	if _, status, _ := b.server.selectMCPRelayTarget(target); status != 200 {
		return false
	}
	b.server.mu.Lock()
	current, exists := b.server.exposedAgentByIDLocked(target)
	b.server.mu.Unlock()
	if exists {
		if enabled, specified := current.Meta["enabled"]; specified && !truthyAny(enabled) {
			return false
		}
	}
	if !b.contentOriginAllowedInMode(target, tool) {
		return false
	}
	return !isChildMCPTarget(b.server, target, b.request) || isChildCatalogTarget(b.server, target, b.request)
}

// contentOriginAllowedInMode applies the read-only execution ceiling to one
// origin.
//
// The origin does not record which action produced the data, so a mixed tool
// is allowed when at least one of its read actions is allowed. A read-only
// script must not be able to read content that was produced by an operation
// the read-only ceiling refuses, for example a shell command.
func (b *codeModeBridge) contentOriginAllowedInMode(target, tool string) bool {
	if !b.readOnly {
		return true
	}
	if readOnlyExecToolAllowed(b.request, target, tool, map[string]any{}) {
		return true
	}
	for action := range readActionTools[tool] {
		if readOnlyExecToolAllowed(b.request, target, tool, map[string]any{"action": action}) {
			return true
		}
	}
	return false
}

// contentSourceAllowed re-checks the caller's current rights on the data of a
// stored source.
//
// A derived result carries every source it was built from. Every one of them
// must still be allowed: a result that was assembled from two reads is not
// readable again as soon as one of the two is denied.
func (b *codeModeBridge) contentSourceAllowed(meta ContentSource) bool {
	if meta.Origin == "" {
		return false
	}
	origins := contentOriginList(meta.Origin)
	if len(origins) == 0 {
		return false
	}
	for _, origin := range origins {
		if origin == contentFreeTextOrigin {
			continue
		}
		pair := strings.SplitN(origin, contentOriginSeparator, 2)
		if len(pair) != 2 || !b.contentOriginAllowed(pair[0], pair[1]) {
			return false
		}
	}
	return true
}

// content serves the content helpers inside one script.
//
// What a script may write is decided by the read-only execution ceiling, and
// the distinction is deliberate:
//
//   - A service audit is the Hub's own trail of what happened. It is not the
//     caller's data and it is not the user's stored sources.
//   - A bounded response cache and the search cache of an allowed read are
//     caches. Building them changes what the Hub has to recompute, not what
//     the user stored.
//   - Creating, changing or deleting a stored source IS a change to the user's
//     data. A read-only run never does it.
//
// So a read-only run may read a stored source, search it and build its search
// index, and it may not create, re-index as a new source, or delete one.
func (b *codeModeBridge) content(this *qjs.This) (*qjs.Value, error) {
	if err := b.entry(); err != nil {
		return nil, err
	}
	if _, err := b.remaining(); err != nil {
		return nil, err
	}
	kind := codeModeStringArg(this, 0)
	arg := codeModeStringArg(this, 1)
	opts := codeModeObjectArg(this, 2)
	principal := operationPrincipal(b.request)
	if principal == "" {
		return nil, b.fail("unauthenticated", "content store requires an authenticated caller", nil)
	}
	source := arg
	if kind == "search" || source == "" {
		source = firstString(opts, "source")
	}
	if kind == "status" || kind == "read" || kind == "readAll" || kind == "indexSource" || (kind == "search" && source != "") {
		reply := b.server.lookupOwner(b.request.WithContext(b.ctx), ownerRead{Action: kind, ID: source, Hint: lookupHint(opts), Opts: opts, Query: arg})
		if reply.Failure != nil {
			// A retryable owner outage refers to the caller's original handle.
			// Keep denied or unknown content out of search error receipts.
			if !reply.Failure.Retryable {
				source = ""
			}
			return nil, b.lookupError(reply.Failure, source)
		}
		for _, origin := range contentOriginList(reply.Origin) {
			if target, tool, ok := strings.Cut(origin, contentOriginSeparator); ok {
				b.recordOrigin(target, tool)
			}
		}
		return b.jsonValue(this, reply.Value), nil
	}
	store, err := b.server.contentStoreForExec()
	if err != nil {
		return nil, b.fail("content_store_unavailable", "opt-in content store is unavailable", nil)
	}
	switch kind {
	case "index":
		if b.readOnly {
			return nil, b.fail("forbidden", "read-only execution cannot create persistent content sources", nil)
		}
		name := firstString(opts, "name")
		origin := contentFreeTextOrigin
		target, tool := firstString(opts, "target"), firstString(opts, "tool")
		if target != "" || tool != "" {
			if !b.contentOriginAllowed(target, tool) {
				return nil, b.fail("forbidden", "index origin target/tool is not authorized", nil)
			}
			origin = contentOriginSingle(target, tool)
		}
		// The indexed text may have been assembled from several reads. The
		// source is bound to every one of them, so a later revocation of any of
		// them also revokes the saved text.
		origin = contentOriginMerge(origin, b.contentOrigins())
		meta, e := b.indexContent(arg, name, origin, "text")
		if e != nil {
			return nil, b.fail("content_index_failed", e.Error(), nil)
		}
		return b.jsonValue(this, meta), nil
	case "search":
		sources, e := store.Sources(principal)
		if e != nil {
			return nil, b.fail("content_search_failed", "content search failed", nil)
		}
		var allowed []string
		for _, meta := range sources {
			if b.contentSourceAllowed(meta) {
				allowed = append(allowed, meta.ID)
			}
		}
		hits, e := store.SearchSources(principal, allowed, arg, intFromAny(opts["limit"]))
		if e != nil {
			return nil, b.fail("content_search_failed", "content search failed", nil)
		}
		return b.jsonValue(this, map[string]any{"hits": hits, "count": len(hits)}), nil
	case "delete":
		if b.readOnly {
			return nil, b.fail("forbidden", "read-only execution cannot delete content sources", nil)
		}
		if h, scoped, err := decodeOwnerHandle(arg); err == nil && scoped && store.standby != nil && h.OwnerID != b.server.localReadbackOwnerID() {
			if err = b.server.deleteAtContentOwner(b.request.WithContext(b.ctx), h.OwnerID, arg); err != nil {
				return nil, b.lookupError(&readOffline, arg)
			}
			return b.jsonValue(this, map[string]any{"deleted": true, "source": arg}), nil
		}
		if err := store.Delete(principal, arg); err != nil {
			return nil, b.fail("content_delete_failed", "content source could not be deleted", nil)
		}
		return b.jsonValue(this, map[string]any{"deleted": true, "source": arg}), nil
	default:
		return nil, b.fail("invalid_arguments", "unknown content helper", nil)
	}
}

// readContentSource operates on one already-authorized source at its physical owner.
func (b *codeModeBridge) readContentSource(store *ContentStore, meta ContentSource, q ownerRead) (any, *lookupFailure) {
	principal, source, opts := operationPrincipal(b.request), meta.ID, q.Opts
	switch q.Action {
	case "indexSource":
		indexed, err := store.IndexSource(principal, source)
		if err != nil {
			return nil, &readOffline
		}
		return contentSourceStatusMap(store, principal, indexed), nil
	case "status":
		return contentSourceStatusMap(store, principal, meta), nil
	case "search":
		hits, err := store.SearchSources(principal, []string{source}, q.Query, intFromAny(opts["limit"]))
		if err != nil {
			return nil, &lookupFailure{"content_search_failed", "content search failed", false}
		}
		return map[string]any{"hits": hits, "count": len(hits)}, nil
	case "read":
		chunk := intFromAny(opts["chunk_id"])
		value, err := store.Read(principal, source, chunk, intFromAny(opts["before"]), intFromAny(opts["after"]), true)
		if err != nil {
			return nil, &lookupFailure{"content_unavailable", "content chunk is unavailable", false}
		}
		return map[string]any{"source": source, "chunk_id": chunk, "text": value}, nil
	case "readAll":
		cap := 2 << 20
		if raw, ok := opts["max_bytes"]; ok {
			n, valid := int64FromAny(raw)
			if !valid || n < 1 || n > 64<<20 {
				return nil, &lookupFailure{"invalid_arguments", "readAll max_bytes must be 1..67108864", false}
			}
			cap = int(n)
		}
		if meta.Bytes > int64(cap) {
			return nil, &lookupFailure{"output_too_large", "source exceeds the readAll byte budget; read individual chunks or raise max_bytes", false}
		}
		if !meta.Complete && !truthy(opts["allow_partial"]) {
			return nil, &lookupFailure{"content_incomplete", "source is explicitly incomplete; pass allow_partial:true to inspect it", false}
		}
		var text strings.Builder
		text.Grow(int(meta.Bytes))
		for id := 1; id <= meta.Chunks; id++ {
			if err := b.ctx.Err(); err != nil {
				return nil, &lookupFailure{"cancelled", "content read was cancelled", false}
			}
			part, readErr := store.Read(principal, source, id, 0, 0, true)
			if readErr != nil {
				return nil, &lookupFailure{"content_unavailable", "a content chunk is missing or expired", false}
			}
			text.WriteString(part)
			if int64(text.Len()) > meta.Bytes {
				return nil, &lookupFailure{"content_incomplete", "source exceeded its declared byte length", false}
			}
		}
		if int64(text.Len()) != meta.Bytes {
			return nil, &lookupFailure{"content_incomplete", "full source bytes could not be reconstructed", false}
		}
		return map[string]any{"source": source, "text": text.String(), "bytes": meta.Bytes, "chunks": meta.Chunks, "format": meta.Format, "complete": meta.Complete}, nil
	}
	return nil, &readInvalid
}
