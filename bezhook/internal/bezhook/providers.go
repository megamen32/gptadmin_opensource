package bezhook

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// ProviderState is reported by the external tunnel providers (cloudflared,
// ngrok). Online=true once the public URL is known.
type ProviderState struct {
	Name   string
	URL    string
	Online bool
	// Exited is set when the provider process ended by itself.
	Exited bool
	Err    string
}

// KnownProviders are the supported tunnel backends.
var KnownProviders = []string{"frp", "cloudflared", "ngrok"}

// ParseProviders parses and validates a comma-separated provider list
// ("cloudflared,ngrok"), preserving order and dropping duplicates.
func ParseProviders(list string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(list, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			continue
		}
		known := false
		for _, k := range KnownProviders {
			if part == k {
				known = true
				break
			}
		}
		if !known {
			return nil, fmt.Errorf("unknown provider %q (known: %s)", part, strings.Join(KnownProviders, ", "))
		}
		if !seen[part] {
			seen[part] = true
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no providers given")
	}
	return out, nil
}

// ExtraBinDirs is where bezhook looks for provider binaries besides PATH.
var ExtraBinDirs = func() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(home, ".bezhook", "bin"), filepath.Join(home, ".local", "bin")}
}

// FindBin returns the path of a provider binary or "" with an install hint.
func FindBin(name string, extraDirs []string) (path, hint string) {
	if p, err := exec.LookPath(name); err == nil {
		return p, ""
	}
	for _, dir := range extraDirs {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, ""
		}
	}
	switch name {
	case "cloudflared":
		return "", "install cloudflared: https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/ (или winget install cloudflare.cloudflared / brew install cloudflared)"
	case "ngrok":
		return "", "install ngrok: https://ngrok.com/download (нужен бесплатный аккаунт и NGROK_AUTHTOKEN)"
	}
	return "", "binary not found: " + name
}

var tryCloudflareRe = regexp.MustCompile(`https://[a-z0-9]([a-z0-9-]*[a-z0-9])?\.trycloudflare\.com`)

// ParseTryCloudflareURL extracts the quick-tunnel URL from cloudflared output.
func ParseTryCloudflareURL(chunk string) string {
	return tryCloudflareRe.FindString(chunk)
}

// extractJSONMessage pulls "message" out of a cloudflared JSON log line.
func extractJSONMessage(line string) string {
	var entry struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		return ""
	}
	return entry.Message
}

// runProviderLoop supervises one provider: (re)start with backoff, report
// transitions through cb, return when ctx is done.
func runProviderLoop(ctx context.Context, name string, start func(ctx context.Context, report func(ProviderState)) error, cb func(ProviderState)) {
	for {
		err := start(ctx, cb)
		if ctx.Err() != nil {
			cb(ProviderState{Name: name, Online: false, Err: "stopped"})
			return
		}
		cb(ProviderState{Name: name, Online: false, Exited: true, Err: fmt.Sprintf("process exited (%v), restarting in 5s", err)})
		if !sleepCtx(ctx, 5*time.Second) {
			return
		}
	}
}

// RunCloudflared runs `cloudflared tunnel --url http://host:port` (free quick
// tunnel, random https://*.trycloudflare.com URL) until ctx is done.
func RunCloudflared(ctx context.Context, opts Options, cb func(ProviderState)) error {
	bin, hint := FindBin("cloudflared", ExtraBinDirs())
	if bin == "" {
		return fmt.Errorf("cloudflared not found: %s", hint)
	}
	args := []string{"tunnel", "--no-autoupdate", "--protocol", "http2", "--url", fmt.Sprintf("http://%s:%d", opts.LocalHost, opts.LocalPort)}
	runProviderLoop(ctx, "cloudflared", func(ctx context.Context, report func(ProviderState)) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		address, reported := "", false
		return runProvider(ctx, bin, args, func(line string) {
			if u := ParseTryCloudflareURL(line); u != "" && address == "" {
				address = u
			}
			// The address comes first, then the connection, then the public name.
			if address != "" && !reported && strings.Contains(line, "Registered tunnel connection") {
				reported = true
				go func(address string) {
					awaitPublicName(ctx, Hostname(address))
					if ctx.Err() == nil {
						report(ProviderState{Name: "cloudflared", URL: address, Online: true})
					}
				}(address)
			}
			// Surface cloudflared's own error lines (JSON logs) so 530-style
			// edge problems are visible in bezhook output.
			if strings.Contains(line, `"level":"error"`) {
				if msg := extractJSONMessage(line); msg != "" {
					report(ProviderState{Name: "cloudflared", Online: false, Err: msg})
				}
			}
		})
	}, cb)
	return nil
}

// ngrokLogURL reads the address from one JSON line of the agent's own log. The
// local agent API on :4040 is not used: a second agent on the same machine
// would answer there with an address that belongs to another link.
func ngrokLogURL(line string) string {
	var entry struct {
		Msg string `json:"msg"`
		URL string `json:"url"`
	}
	if json.Unmarshal([]byte(line), &entry) != nil || entry.Msg != "started tunnel" || !strings.HasPrefix(entry.URL, "https://") {
		return ""
	}
	return entry.URL
}

// RunNgrok runs `ngrok http <host>:<port>` (free personal tier; needs
// NGROK_AUTHTOKEN in the environment or a configured account) until ctx is done.
func RunNgrok(ctx context.Context, opts Options, cb func(ProviderState)) error {
	bin, hint := FindBin("ngrok", ExtraBinDirs())
	if bin == "" {
		return fmt.Errorf("ngrok not found: %s", hint)
	}
	args := []string{"http", fmt.Sprintf("%s:%d", opts.LocalHost, opts.LocalPort), "--log", "stdout", "--log-format", "json"}
	runProviderLoop(ctx, "ngrok", func(ctx context.Context, report func(ProviderState)) error {
		online := false
		err := runProvider(ctx, bin, args, func(line string) {
			if u := ngrokLogURL(line); u != "" {
				online = true
				report(ProviderState{Name: "ngrok", URL: u, Online: true})
			}
		})
		if !online && ctx.Err() == nil {
			return fmt.Errorf("ngrok exited early (нет authtoken? задай NGROK_AUTHTOKEN): %w", err)
		}
		return err
	}, cb)
	return nil
}

// runProvider starts one provider process, passes every output line to onLine
// and returns when the process ends or ctx is done.
func runProvider(ctx context.Context, bin string, args []string, onLine func(string)) error {
	// Linux ties the child to the thread that started it; see endWithParent.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Cancel = func() error { killTree(cmd.Process); return nil }
	cmd.WaitDelay = 3 * time.Second
	setPgid(cmd)
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		return err
	}
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		sc := bufio.NewScanner(reader)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			onLine(sc.Text())
		}
		// Keep draining after an overlong line, or the provider would block.
		_, _ = io.Copy(io.Discard, reader)
	}()
	err := cmd.Wait()
	_ = writer.Close()
	<-scanned
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
