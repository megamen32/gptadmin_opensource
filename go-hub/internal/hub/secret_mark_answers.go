package hub

import (
	"encoding/json"
	"net/http"
	"slices"
)

// Answers of secret_request and secret_status carry the mark an agent writes
// back for each secret, so it never has to guess the label.

// secretMarkFor is the mark text for one secret, given the names of the
// secrets the caller can see.
func secretMarkFor(ref, name string, visibleNames []string) string {
	return secretMarkText(secretMarkLabel(ref, name, visibleNames))
}

// metaWithMark is a secret's metadata with its mark added. SecretMeta itself
// is unchanged, so stored and peer-facing data keep their shape.
func metaWithMark(meta SecretMeta, mark string) map[string]any {
	out := map[string]any{}
	if raw, err := json.Marshal(meta); err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	out["mark"] = mark
	return out
}

// metasWithMarks adds each secret's mark, given the caller's visible names.
func metasWithMarks(metas []SecretMeta, visibleNames []string) []map[string]any {
	out := make([]map[string]any, 0, len(metas))
	for _, meta := range metas {
		out = append(out, metaWithMark(meta, secretMarkFor(meta.Ref, meta.Name, visibleNames)))
	}
	return out
}

// callerSecretNames lists the names of the ready secrets the caller may see.
func (s *Server) callerSecretNames(r *http.Request, owner string) []string {
	if s.secretStore == nil {
		return nil
	}
	found := s.secretStore.findVisible(secretOwners(r, owner), SecretQuery{})
	names := make([]string, 0, len(found))
	for _, meta := range found {
		if meta.Name != "" {
			names = append(names, meta.Name)
		}
	}
	return names
}

// withSavedForSite adds saved_for_site: the marks of other saved secrets of the
// requested site and account. An agent that asked for a name of its own then
// sees the secret it probably meant.
func (s *Server) withSavedForSite(r *http.Request, owner string, answer map[string]any, meta SecretRequestMeta, own ...string) map[string]any {
	found := s.lookupBeforeRequest(r, owner, SecretRequestMeta{Scope: meta.Scope, Account: meta.Account})
	if marks := otherMarks(found, own, s.callerSecretNames(r, owner)); len(marks) > 0 {
		answer["saved_for_site"] = marks
	}
	return answer
}

// otherMarks lists the marks of the found secrets whose refs are not in own.
func otherMarks(found []SecretMeta, own, visibleNames []string) []string {
	var marks []string
	for _, meta := range found {
		if !slices.Contains(own, meta.Ref) {
			marks = append(marks, secretMarkFor(meta.Ref, meta.Name, visibleNames))
		}
	}
	return marks
}
