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

// withShellMarkDisplay keeps the caller's shell arguments, so that the job
// created for this request shows the marks and never the rewritten text.
func withShellMarkDisplay(r *http.Request, displayArgs map[string]any) *http.Request {
	if r == nil || len(displayArgs) == 0 {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), shellMarkDisplayKey{}, displayArgs))
}

func shellMarkDisplayFromRequest(r *http.Request) map[string]any {
	if r == nil {
		return nil
	}
	displayArgs, _ := r.Context().Value(shellMarkDisplayKey{}).(map[string]any)
	return displayArgs
}

// shellMarkDisplayCmd is the cmd text of a caller's shell arguments, or "" when there is none.
func shellMarkDisplayCmd(displayArgs map[string]any) string {
	for _, key := range []string{"cmd", "command"} {
		if text, ok := displayArgs[key].(string); ok && text != "" {
			return text
		}
	}
	return ""
}

// shellDisplayCmd is the command shown in jobs: the caller's text when a mark
// was rewritten, else the command, else the argv joined for display.
func shellDisplayCmd(job *shellJob) string {
	if job.DisplayCmd != "" {
		return job.DisplayCmd
	}
	if job.Cmd != "" {
		return job.Cmd
	}
	argv, _ := argvStrings(shellArgumentsForView(job)["argv"])
	return strings.Join(argv, " ")
}

// shellArgumentsForView copies the job arguments with the caller's shell values
// in place of the executed ones. A nil display value means the caller did not send that key.
func shellArgumentsForView(job *shellJob) map[string]any {
	args := cloneMap(job.Arguments)
	if job.DisplayArguments != nil {
		for key, value := range job.DisplayArguments {
			if value == nil {
				delete(args, key)
			} else {
				args[key] = value
			}
		}
		return args
	}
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

// markShellArgs is the one place that reads the marks of a shell_exec call.
// It rewrites them into secret_env entries before the existing secret path
// runs, and returns the notes and the caller's display command from the same
// scan. Other targets are never rewritten, so they have no display or notes.
// A5 is checked here, where the secret scopes are known.
func (s *Server) markShellArgs(r *http.Request, target string, args map[string]any) (shellMarkArgs, error) {
	if !strings.HasPrefix(target, "shell:") {
		return shellMarkArgs{args: args}, nil
	}
	rewritten, err := rewriteShellArgMarks(args, s.executorIsWindows(target))
	if err != nil || len(rewritten.env) == 0 {
		return rewritten, err
	}
	if err := s.checkMarkHosts(r, envKeys(rewritten.env), shellMarkHostText(args)); err != nil {
		return shellMarkArgs{}, err
	}
	return rewritten, nil
}

// shellMarkHostText is the part of a shell call that is searched for the site
// it goes to.
func shellMarkHostText(args map[string]any) string {
	argv, _ := argvStrings(args["argv"])
	return firstString(args, "cmd", "command") + "\n" + firstString(args, "stdin") + "\n" + strings.Join(argv, "\n")
}

// remoteMarkHostError is the check of checkMarkHosts for a secret that only the
// writer holds: its sites are known once the writer has answered.
func remoteMarkHostError(fromMark bool, key string, scopes []string, args map[string]any) error {
	if !fromMark {
		return nil
	}
	if host := markHostConflict(scopes, shellMarkHostText(args)); host != "" {
		return markHostError(key, markScopeHost(scopes), host)
	}
	return nil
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
// (A3). The host check applies to those marks only, never to explicit
// placeholders. It returns the first key that was rewritten, for the A4
// message, or "" when no mark was rewritten.
func (s *Server) markToolArgs(r *http.Request, args map[string]any) (map[string]any, string, error) {
	rewritten, keys := placeholderArgs(args)
	if len(keys) == 0 {
		return args, "", nil
	}
	out := rewritten.(map[string]any)
	if err := s.checkMarkHosts(r, keys, firstString(out, "url")); err != nil {
		return nil, "", err
	}
	return out, keys[0], nil
}

// markUnknownFor maps a missing secret to the A4 refusal when the failure came from a mark.
// A refusal that already names its mark is kept.
func markUnknownFor(key string, err error) error {
	var named unknownMark
	if errors.As(err, &named) {
		return err
	}
	if key != "" && errors.Is(err, ErrSecretNotFound) {
		return markUnknownError(key)
	}
	return err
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
