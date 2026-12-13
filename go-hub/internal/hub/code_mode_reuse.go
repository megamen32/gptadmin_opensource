package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

func rejectDuplicateJSONKeys(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	var scan func() error
	scan = func() error {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("duplicate JSON key")
				}
				seen[name] = true
				if err := scan(); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := scan(); err != nil {
					return err
				}
			}
		default:
			return errors.New("invalid JSON")
		}
		_, err = dec.Token()
		return err
	}
	if err := scan(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid JSON")
	}
	return nil
}

func containsDraftKey(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if key == "draft" || key == "reuse" || key == "draft_read" || key == "draft_delete" || containsDraftKey(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if containsDraftKey(child) {
				return true
			}
		}
	}
	return false
}

type codeModeDraft struct {
	Code     string            `json:"code"`
	Literals map[string]string `json:"literals"`
}

var draftIdentifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)
var draftSensitive = regexp.MustCompile(`(?i)(bearer\s+\S+|-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:sk-|ghp_|github_pat_)[a-z0-9_-]{12,}|(?:password|secret|api[_-]?key|authorization)\s*[:=]\s*["'][^"']{4,})`)

// The namespace is distinct from ordinary content, which must never list drafts.
func draftPrincipal(r *http.Request) string {
	if r == nil || connectionPrincipal(r) == "" {
		return ""
	}
	scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope)
	if ok && scope.Key != "" {
		return connectionDigest("code-draft-v1", connectionPrincipal(r), scope.Key)
	}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	binding := firstString(claims, "oauth_binding_id")
	origin, ok := r.Context().Value(launchConnectionKey{}).(executionOrigin)
	if !ok || binding == "" || origin.ConnectionID != binding {
		return ""
	}
	profile, _ := AccessProfileFromRequest(r)
	return connectionDigest("code-draft-v1", claims["iss"], claims["aud"], claims["sub"], claims["client_id"], binding, profile.ID, profile.Version)
}

func (s *Server) codeDraftPrincipal(r *http.Request) string {
	principal := draftPrincipal(r)
	if principal == "" {
		return ""
	}
	if scope, ok := r.Context().Value(connectionContextKey{}).(connectionScope); ok && scope.Key != "" {
		return principal
	}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	if !s.oauthConnectionBelongs(firstString(claims, "client_id"), firstString(claims, "oauth_binding_id")) {
		return ""
	}
	return principal
}

func draftBindings(raw any) (map[string]string, error) {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil, errors.New("literals must be a nonempty object of strings")
	}
	out := make(map[string]string, len(m))
	total := 0
	for name, value := range m {
		text, ok := value.(string)
		if !ok || !draftIdentifier.MatchString(name) || strings.HasPrefix(name, "__codeMode") {
			return nil, errors.New("invalid literal binding")
		}
		total += len(name) + len(text)
		if total > codeModeMaxCodeBytes {
			return nil, errors.New("literal bindings exceed execution budget")
		}
		out[name] = text
	}
	return out, nil
}

func draftExpanded(code string, literals map[string]string) string {
	keys := make([]string, 0, len(literals))
	for name := range literals {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, name := range keys {
		value, _ := json.Marshal(literals[name])
		b.WriteString("const ")
		b.WriteString(name)
		b.WriteByte('=')
		b.Write(value)
		b.WriteString(";\n")
	}
	b.WriteString(code)
	return b.String()
}

func (s *Server) safeCodeDraft(r *http.Request, d codeModeDraft) bool {
	encoded, err := json.Marshal(d)
	if err != nil {
		return false
	}
	mask, err := s.outputMask(r, true)
	if err != nil || mask.text(string(encoded)) != string(encoded) || draftSensitive.MatchString(d.Code) {
		return false
	}
	for name, value := range d.Literals {
		if isSensitiveControlKey(name) || draftSensitive.MatchString(name+"="+value) {
			return false
		}
	}
	return true
}

func (s *Server) saveCodeDraft(r *http.Request, d codeModeDraft) string {
	principal := s.codeDraftPrincipal(r)
	if principal == "" || !s.safeCodeDraft(r, d) {
		return ""
	}
	encoded, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	store, err := s.contentStoreForExec()
	if err != nil || store.standby != nil {
		return ""
	}
	entry, err := store.SaveFormatted(principal, "private-draft", "private-draft", "json", string(encoded))
	if err != nil {
		return ""
	}
	return entry.ID
}

func draftExcerpt(code string, offset, limit int) (string, error) {
	if offset < 0 || offset > len(code) || limit < 1 || limit > 4096 || (offset < len(code) && !utf8.RuneStart(code[offset])) {
		return "", errors.New("invalid excerpt bounds")
	}
	end := min(offset+limit, len(code))
	for end > offset && end < len(code) && !utf8.RuneStart(code[end]) {
		end--
	}
	return code[offset:end], nil
}

func (s *Server) loadCodeDraft(r *http.Request, revision string) (codeModeDraft, error) {
	var d codeModeDraft
	principal := s.codeDraftPrincipal(r)
	if principal == "" || revision == "" {
		return d, errors.New("draft unavailable")
	}
	store, err := s.contentStoreForExec()
	if err != nil {
		return d, errors.New("draft unavailable")
	}
	meta, err := store.Source(principal, revision)
	if err != nil || meta.Name != "private-draft" || meta.Origin != "private-draft" || !meta.Complete {
		return d, errors.New("draft unavailable")
	}
	var b strings.Builder
	for i := 1; i <= meta.Chunks; i++ {
		part, err := store.Read(principal, revision, i, 0, 0, true)
		if err != nil {
			return d, errors.New("draft unavailable")
		}
		b.WriteString(part)
	}
	if int64(b.Len()) != meta.Bytes || json.Unmarshal([]byte(b.String()), &d) != nil || !s.safeCodeDraft(r, d) {
		return codeModeDraft{}, errors.New("draft unavailable")
	}
	return d, nil
}

func (s *Server) deleteCodeDraft(r *http.Request, revision string) error {
	principal := s.codeDraftPrincipal(r)
	if principal == "" || revision == "" {
		return errors.New("draft unavailable")
	}
	store, err := s.contentStoreForExec()
	if err != nil {
		return errors.New("draft unavailable")
	}
	meta, err := store.Source(principal, revision)
	if err != nil || meta.Name != "private-draft" || meta.Origin != "private-draft" {
		return errors.New("draft unavailable")
	}
	return store.Delete(principal, revision)
}
