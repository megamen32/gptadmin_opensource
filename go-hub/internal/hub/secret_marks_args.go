package hub

import (
	"fmt"
	"sort"
	"strings"
)

// rewriteShellArgMarks rewrites the marks of shell_exec arguments. cmd and argv
// become environment references, and so does the stdin of the mcp.sh helper. A
// stdin that is not the helper's, and an env value that is not exactly one mark,
// stay text and are listed in notes. An env value that is exactly one mark moves
// to secret_env under the same name. On a Windows executor nothing is rewritten
// and every mark is listed in notes.
func rewriteShellArgMarks(args map[string]any, windows bool) (shellMarkArgs, error) {
	cmdKey := "cmd"
	cmd, hasCmd := args["cmd"].(string)
	if !hasCmd {
		cmdKey = "command"
		cmd, hasCmd = args["command"].(string)
	}
	stdin, hasStdin := args["stdin"].(string)
	helperStdin := hasStdin && isMCPShHelperArgv(args["argv"])
	argv, hasArgv := argvStrings(args["argv"])
	argvMarks := hasArgv && !isMCPShHelperArgv(args["argv"])
	env := mapValue(args["env"])
	if windows {
		return shellMarkArgs{args: args, notes: windowsMarkNotes(cmd, hasCmd, stdin, hasStdin, helperStdin, argv, hasArgv, env)}, nil
	}
	existing, secretEnvPresent := args["secret_env"]
	existingMap, secretEnvIsMap := existing.(map[string]any)
	texts := []string{cmd, stdin}
	texts = append(texts, argv...)
	texts = append(texts, mapKeys(env)...)
	texts = append(texts, mapKeys(existingMap)...)
	reserved := strings.Join(texts, "\x00")

	out := cloneMap(args)
	merged := map[string]string{}
	var notes []string
	first := 1
	if hasCmd {
		scan := scanShellMarks(cmd, reserved, first, true)
		out[cmdKey] = scan.out
		mergeMarkEnv(merged, scan.env)
		notes = append(notes, scan.left...)
		first = scan.next
	}
	if argvMarks {
		scan := rewriteArgvMarks(argv, reserved, first)
		out["argv"] = argvLike(args["argv"], scan.argv)
		mergeMarkEnv(merged, scan.env)
		notes = append(notes, scan.left...)
		first = scan.next
	}
	if hasStdin {
		if helperStdin {
			scan := scanShellMarks(stdin, reserved, first, true)
			out["stdin"] = scan.out
			mergeMarkEnv(merged, scan.env)
			notes = append(notes, scan.left...)
			first = scan.next
		} else {
			notes = append(notes, plainMarkNotes(stdin, markNoteStdin)...)
		}
	}
	envOut := cloneMap(env)
	moved := map[string]string{}
	for _, name := range sortedNames(env) {
		text, isText := env[name].(string)
		if !isText {
			continue
		}
		if key, ok := markReferenceKey(text); ok {
			if _, clash := existingMap[name]; clash {
				return shellMarkArgs{}, errSecretMarkEnvConflict(name)
			}
			moved[name] = key
			delete(envOut, name)
			continue
		}
		notes = append(notes, plainMarkNotes(text, func(key string) string { return markNoteEnvValue(name, key) })...)
	}
	if len(merged) == 0 && len(moved) == 0 {
		return shellMarkArgs{args: args, notes: dedupeStrings(notes)}, nil
	}
	if secretEnvPresent && !secretEnvIsMap {
		return shellMarkArgs{}, errSecretMarkEnvironment
	}
	secretEnv := cloneMap(existingMap)
	for name, key := range merged {
		secretEnv[name] = key
	}
	for name, key := range moved {
		secretEnv[name] = key
		merged[name] = key
	}
	out["secret_env"] = secretEnv
	if _, had := args["env"]; had {
		out["env"] = envOut
	}
	display := ""
	if hasCmd && out[cmdKey] != cmd {
		display = cmd
	}
	return shellMarkArgs{args: out, env: merged, display: display, displayArgs: shellDisplayArguments(args), notes: dedupeStrings(notes), changed: true}, nil
}

// shellDisplayKeys are the shell_exec arguments that a rewrite can change.
var shellDisplayKeys = []string{"cmd", "command", "argv", "stdin", "env", "secret_env"}

// shellDisplayArguments keeps the caller's values of the shell keys. A key that
// the caller did not send is kept as nil, which views read as absent.
func shellDisplayArguments(args map[string]any) map[string]any {
	out := make(map[string]any, len(shellDisplayKeys))
	for _, key := range shellDisplayKeys {
		out[key] = args[key]
	}
	return out
}

// argvLike returns argv in the same Go type as the caller's argv.
func argvLike(original any, argv []string) any {
	if _, typed := original.([]string); typed {
		return append([]string(nil), argv...)
	}
	out := make([]any, len(argv))
	for i, word := range argv {
		out[i] = word
	}
	return out
}

// mergeMarkEnv adds the environment names of one scan to the total.
func mergeMarkEnv(total, scan map[string]string) {
	for name, key := range scan {
		total[name] = key
	}
}

// plainMarkNotes lists the marks of text that stay text, for text that is not shell source.
func plainMarkNotes(text string, note func(key string) string) []string {
	var out []string
	for _, key := range markKeys(text) {
		if key == hiddenMarkKey {
			out = append(out, markNoteHidden())
		} else {
			out = append(out, note(key))
		}
	}
	return out
}

// windowsMarkNotes lists every mark of a Windows call, since none is rewritten.
func windowsMarkNotes(cmd string, hasCmd bool, stdin string, hasStdin, helperStdin bool, argv []string, hasArgv bool, env map[string]any) []string {
	var notes []string
	if hasCmd {
		notes = append(notes, scanShellMarks(cmd, cmd, 1, false).left...)
	}
	if hasStdin && helperStdin {
		notes = append(notes, scanShellMarks(stdin, stdin, 1, false).left...)
	} else if hasStdin {
		notes = append(notes, plainMarkNotes(stdin, markNoteWindows)...)
	}
	if hasArgv {
		for _, word := range argv {
			notes = append(notes, plainMarkNotes(word, markNoteWindows)...)
		}
	}
	for _, name := range sortedNames(env) {
		if text, ok := env[name].(string); ok {
			notes = append(notes, plainMarkNotes(text, markNoteWindows)...)
		}
	}
	return dedupeStrings(notes)
}

// sortedNames lists the keys of an object in order, so notes and names are stable.
func sortedNames(m map[string]any) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// markNoteStdin explains a mark in stdin that is not the mcp.sh helper's.
func markNoteStdin(key string) string {
	return "<secret:" + key + "> in stdin was left as text. Pass it with secret_env {\"PASS\":\"<secret:" + key + ">\"} and read PASS from the environment."
}

// markNoteEnvValue explains a mark inside an env value that is not exactly one mark.
func markNoteEnvValue(name, key string) string {
	return "<secret:" + key + "> in env " + name + " was left as text. Pass the whole value as one mark with secret_env {\"" + name + "\":\"<secret:" + key + ">\"}."
}

// errSecretMarkEnvConflict refuses an env name that secret_env also sets.
func errSecretMarkEnvConflict(name string) error {
	return fmt.Errorf("%s is set in both env and secret_env; keep only one", name)
}
