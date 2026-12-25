package hub

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

// A virtual path, never interpreted as a filename or sent to a file executor.
const protectedOutputPrefix = "/.gptadmin/issuer-output/"

// Use the existing quota/expiry implementation in a private, non-indexed store.
// Shell output must not become searchable by an exec-content principal.
func (s *Server) protectedStoreLocked() (*ContentStore, error) {
	if s.cfg.ConfigDir == "" {
		return nil, errOutputUnavailable
	}
	dir := filepath.Join(s.cfg.ConfigDir, "protected-output")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return OpenContentStore(filepath.Join(dir, "streams.sqlite"), ContentLimits{
		MaxSourceBytes: int64(s.hubSettingIntLocked("content_source_max_bytes")),
		MaxTotalBytes:  int64(s.hubSettingIntLocked("content_total_max_bytes")),
		MaxSources:     s.hubSettingIntLocked("content_max_sources"),
		TTL:            time.Duration(s.hubSettingIntLocked("content_ttl_seconds")) * time.Second,
	})
}

func maskedStream(streams, result map[string]any, stream string, mask *outputMask) []byte {
	encoded, ok := streams[stream].(string)
	if !ok || len(encoded) > base64.StdEncoding.EncodedLen(receiptredaction.MaxSealedStream) {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) == 0 || len(raw) > receiptredaction.MaxSealedStream || len(raw) != intFromAny(result[stream+"_bytes"]) {
		return nil
	}
	text := mask.text(string(raw))
	clear(raw)
	if text == "[output withheld: masking limit]" {
		return nil
	}
	return []byte(text)
}

func (s *Server) retainProtectedStreamsLocked(id string, streams, result map[string]any, mask *outputMask) {
	store, err := s.protectedStoreLocked()
	if err != nil {
		return
	}
	defer store.Close()
	for _, stream := range []string{"stdout", "stderr"} {
		data := maskedStream(streams, result, stream, mask)
		if data == nil {
			continue
		}
		source, err := store.SaveFormatted(id+":"+stream, stream, "shell_exec", stream, string(data))
		if err != nil {
			continue
		}
		result["_spilled"], result[stream+"_path"] = true, protectedOutputPrefix+source.ID
	}
}

func (s *Server) protectedSnapshot(id, stream, source string) ([]byte, error) {
	// Recheck whole streams serially so parallel range requests cannot multiply
	// the issuer's full-stream memory allowance.
	s.protectedReadMu.Lock()
	defer s.protectedReadMu.Unlock()
	s.mu.Lock()
	store, err := s.protectedStoreLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	defer store.Close()
	principal := id + ":" + stream
	meta, err := store.Source(principal, source)
	if err != nil || !meta.Complete || meta.Bytes > store.limits.MaxSourceBytes {
		return nil, errOutputUnavailable
	}
	rows, err := store.db.Query(`SELECT body FROM content_chunks WHERE principal=? AND source_id=? ORDER BY chunk_id`, principal, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var part string
		if rows.Scan(&part) != nil || int64(b.Len()+len(part)) > meta.Bytes {
			return nil, errOutputUnavailable
		}
		b.WriteString(part)
	}
	if rows.Err() != nil || int64(b.Len()) != meta.Bytes {
		return nil, errOutputUnavailable
	}
	mask, err := s.buildOutputMask(false, false, false, nil, nil)
	if err != nil {
		return nil, err
	}
	text := mask.text(b.String())
	if text == "[output withheld: masking limit]" {
		return nil, errOutputUnavailable
	}
	return []byte(text), nil
}

func (s *Server) serveProtectedOutput(w http.ResponseWriter, id string, in adminTaskOutputInput, source string) {
	data, err := s.protectedSnapshot(id, in.Stream, source)
	if err != nil {
		writeJSON(w, 503, map[string]any{"detail": "protected output unavailable"})
		return
	}
	writeProtectedChunk(w, in, source, data)
}

func writeProtectedChunk(w http.ResponseWriter, in adminTaskOutputInput, source string, data []byte) {
	digest := fleetTransferDigest(data)
	transfer := source + "." + digest
	if in.Action != "download_begin" && in.TransferID != transfer || in.Offset > int64(len(data)) {
		writeJSON(w, 409, map[string]any{"detail": "output snapshot changed"})
		return
	}
	row := map[string]any{"transfer_id": transfer, "size": len(data), "sha256": digest}
	if in.Action == "download_chunk" {
		limit := in.MaxBytes
		if limit == 0 {
			limit = adminOutputChunkLimit
		}
		end := min(in.Offset+limit, int64(len(data)))
		chunk := data[in.Offset:end]
		row["offset"], row["next_offset"], row["eof"] = in.Offset, end, end == int64(len(data))
		row["data_base64"], row["chunk_sha256"] = base64.StdEncoding.EncodeToString(chunk), fleetTransferDigest(chunk)
	}
	writeJSON(w, 200, map[string]any{"transfer": row})
}
