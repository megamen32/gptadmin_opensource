package hub

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
)

// Edge code for secret marks: it reads the vault and the executor registry,
// and hands the pure decisions of secret_marks.go to the existing paths.

type shellMarkDisplayKey struct{}

// withShellMarkDisplay keeps the command as the caller wrote it, so that the
// job created for this request shows the mark and never the rewritten text.
func withShellMarkDisplay(r *http.Request, display string) *http.Request {
	if r == nil || display == "" {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), shellMarkDisplayKey{}, display))
}

func shellMarkDisplayFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	display, _ := r.Context().Value(shellMarkDisplayKey{}).(string)
	return display
}

// shellDisplayCmd is the command shown in jobs: the caller's text when a mark
// was rewritten for execution, else the command itself.
func shellDisplayCmd(job *shellJob) string {
	if job.DisplayCmd != "" {
		return job.DisplayCmd
	}
	return job.Cmd
}

// shellArgumentsForView copies the job arguments with the displayed command in place of the executed one.
func shellArgumentsForView(job *shellJob) map[string]any {
	args := cloneMap(job.Arguments)
	if job.DisplayCmd == "" {
		return args
	}
	for _, key := range []string{"cmd", "command"} {
		if _, ok := args[key]; ok {
			args[key] = job.DisplayCmd
		}
	}
	return args
}

// executorIsWindows reports whether the registered executor is a Windows host.
func (s *Server) executorIsWindows(target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	agent := s.agents[target]
	return agent != nil && strings.EqualFold(firstString(agent.Meta, "os"), "windows")
}

// markSecretScopes returns the scopes of the caller's visible secret that a
// mark names, by reference first and then by name, as resolveVisible does.
func (s *Server) markSecretScopes(r *http.Request, key string) []string {
	if s.secretStore == nil || s.secretStoreErr != nil {
		return nil
	}
	owners := secretOwners(r, secretOwnerFingerprint(r))
	for _, meta := range s.secretStore.findVisible(owners, SecretQuery{}) {
		if meta.Ref == key {
			return meta.Scope
		}
	}
	if found := s.secretStore.findVisible(owners, SecretQuery{Name: key}); len(found) > 0 {
		return found[0].Scope
	}
	return nil
}

// markShellArgs rewrites the marks of a shell_exec call into secret_env
// entries before the existing secret path runs. A5 is checked here, where
// the secret scopes are known.
func (s *Server) markShellArgs(r *http.Request, target string, args map[string]any) (shellMarkArgs, error) {
	if !strings.HasPrefix(target, "shell:") {
		return shellMarkArgs{args: args}, nil
	}
	rewritten, err := rewriteShellArgMarks(args, s.executorIsWindows(target))
	if err != nil || len(rewritten.env) == 0 {
		return rewritten, err
	}
	text := firstString(args, "cmd", "command") + "\n" + firstString(args, "stdin")
	if err := s.checkMarkHosts(r, envKeys(rewritten.env), text); err != nil {
		return shellMarkArgs{}, err
	}
	return rewritten, nil
}

// checkMarkHosts refuses a mark whose secret belongs to a site other than the
// URL in text. Explicit secret_env entries are never passed here.
func (s *Server) checkMarkHosts(r *http.Request, keys []string, text string) error {
	for _, key := range keys {
		scopes := s.markSecretScopes(r, key)
		if host := markHostConflict(scopes, text); host != "" {
			return markHostError(key, markScopeHost(scopes), host)
		}
	}
	return nil
}

// envKeys returns the mark keys of an environment map, sorted by variable name.
func envKeys(env map[string]string) []string {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	keys := make([]string, 0, len(names))
	for _, name := range names {
		keys = append(keys, env[name])
	}
	return keys
}

// markToolArgs rewrites whole-string marks in the arguments of a non-shell tool
// (A3). It returns the first key that was rewritten, for the A4 message, or ""
// when no mark was rewritten.
func (s *Server) markToolArgs(r *http.Request, args map[string]any) (map[string]any, string, error) {
	rewritten, changed := placeholderArgs(args)
	if !changed {
		return args, "", nil
	}
	out := rewritten.(map[string]any)
	keys := placeholderKeys(out)
	if err := s.checkMarkHosts(r, keys, firstString(out, "url")); err != nil {
		return nil, "", err
	}
	first := ""
	if len(keys) > 0 {
		first = keys[0]
	}
	return out, first, nil
}

// markUnknownFor maps a missing secret to the A4 refusal when the failure came from a mark.
func markUnknownFor(key string, err error) error {
	if key != "" && errors.Is(err, ErrSecretNotFound) {
		return markUnknownError(key)
	}
	return err
}

// shellMarkNotesAndDisplay returns the notes and the caller's command for a shell call.
func (s *Server) shellMarkNotesAndDisplay(target string, args map[string]any) ([]string, string) {
	rewritten, err := rewriteShellArgMarks(args, s.executorIsWindows(target))
	if err != nil {
		return nil, ""
	}
	return rewritten.notes, rewritten.display
}

// withSecretMarkNotes adds secret_notes to a shell response when marks stayed text.
func withSecretMarkNotes(resp map[string]any, notes []string) map[string]any {
	if len(notes) == 0 || resp == nil {
		return resp
	}
	out := cloneMap(resp)
	out["secret_notes"] = notes
	return out
}
