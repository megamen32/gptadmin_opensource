package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// The refusal comes from the executor, which may be the previous version, so
// the text names the limits of both.
const oversizedOfferMessage = "the command with all its input (cmd, argv, stdin, env, tool arguments) is larger than this executor accepts in one call; nothing ran. The limit is 8 MB, and 16 KB on an executor older than 1278. Do not split the data: put it into a file on the target with file_share, which has no size limit, and pass the path"

// oversizedOfferText also names the sizes, so that a short command refused for
// something else in the offer does not look like the caller's fault.
func oversizedOfferText(job *shellJob, settings map[string]any) string {
	size := func(v any) int {
		raw, _ := json.Marshal(v)
		return len(raw)
	}
	input := size(map[string]any{"arguments": job.Arguments, "cmd": job.Cmd, "env": job.Env})
	environmentSize := 0
	if len(job.Env) > 0 {
		environmentSize = size(job.Env)
	}
	return fmt.Sprintf("%s. Sizes here: your input %d bytes (env %d, stdin %d), added by the Hub about %d bytes", oversizedOfferMessage,
		input, environmentSize, len(firstString(job.Arguments, "stdin")), size(shellQueuePayload(job, settings))-input)
}

const oversizedStdinMessage = "shell_exec stdin is over 1048576 bytes; nothing ran. Do not split the data: put it into a file on the target with file_share, which has no size limit, and pass the path"

// validateShellExecArguments protects the queue before a task is persisted.
// cmd retains the legacy shell command contract. argv always means direct
// process execution and is never converted to a shell command string.
func validateShellExecArguments(args map[string]any) error {
	if raw, present := args["stdin"]; present {
		source, ok := raw.(string)
		if len(source) > 1<<20 {
			return errors.New(oversizedStdinMessage)
		}
		if !ok || strings.ContainsRune(source, '\x00') || !utf8.ValidString(source) {
			return errors.New("shell_exec stdin must be valid UTF-8 without NUL")
		}
	}
	raw, hasArgv := args["argv"]
	_, hasCmd := args["cmd"]
	_, hasCommand := args["command"]
	if hasArgv {
		if hasCmd || hasCommand {
			return errors.New("shell_exec accepts cmd or argv, not both")
		}
		items := []string{}
		switch values := raw.(type) {
		case []string:
			items = values
		case []any:
			for _, item := range values {
				value, ok := item.(string)
				if !ok {
					return errors.New("shell_exec argv entries must be strings")
				}
				items = append(items, value)
			}
		default:
			return errors.New("shell_exec argv must be an array")
		}
		if len(items) == 0 || len(items) > 256 {
			return errors.New("shell_exec argv must have 1..256 entries")
		}
		bytes := 0
		for i, item := range items {
			if strings.ContainsRune(item, '\x00') || !utf8.ValidString(item) {
				return fmt.Errorf("shell_exec argv[%d] contains NUL or invalid UTF-8", i)
			}
			if i == 0 && strings.TrimSpace(item) == "" {
				return errors.New("shell_exec argv[0] must identify an executable")
			}
			bytes += len(item)
			if bytes > 1<<20 {
				return errors.New("shell_exec argv exceeds 1048576 bytes")
			}
		}
		return nil
	}
	if strings.TrimSpace(firstString(args, "cmd", "command")) == "" {
		return errors.New("missing cmd or argv")
	}
	return nil
}
