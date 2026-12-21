package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type adminPairRecord struct {
	Peer      string   `json:"peer"`
	Target    string   `json:"target"`
	Words     []string `json:"words"`
	ExpiresMS int64    `json:"expires_ms"`
	Tools     []string `json:"tools"`
}

func validPairLabel(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && strings.IndexFunc(value, func(r rune) bool {
		return !unicode.IsPrint(r) || r == utf8.RuneError
	}) < 0
}

func activePairRecord(data []byte, nowMS int64) (adminPairRecord, bool) {
	var record adminPairRecord
	if json.Unmarshal(data, &record) != nil || record.ExpiresMS <= nowMS || record.ExpiresMS > 8640000000000000 ||
		!validPairLabel(record.Peer) || !validPairLabel(record.Target) || len(record.Words) != 3 || record.Tools == nil {
		return adminPairRecord{}, false
	}
	for _, word := range record.Words {
		if !validPairLabel(word) || strings.IndexFunc(word, unicode.IsSpace) >= 0 {
			return adminPairRecord{}, false
		}
	}
	for _, tool := range record.Tools {
		if !validPairLabel(tool) {
			return adminPairRecord{}, false
		}
	}
	return record, true
}

func readLocalPairRecord(dir string) ([]byte, error) {
	if dir == "" {
		return nil, os.ErrNotExist
	}
	path := filepath.Join(dir, "direct-mcp", "pair-confirmation.json")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, os.ErrPermission
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm() != 0600 {
		return nil, os.ErrPermission
	}
	const maxRecordBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	if len(data) > maxRecordBytes {
		return nil, errors.New("pair confirmation too large")
	}
	return data, err
}

func (s *Server) adminPairConfirmation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "GET required"})
		return
	}
	data, err := readLocalPairRecord(s.cfg.ConfigDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"detail": "Pair confirmation unavailable"})
		return
	}
	nowMS := time.Now().UnixMilli()
	record, active := activePairRecord(data, nowMS)
	if !active {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"peer": record.Peer, "target": record.Target, "words": record.Words,
		"tools": record.Tools, "expires_ms": record.ExpiresMS, "now_ms": nowMS,
	})
}
