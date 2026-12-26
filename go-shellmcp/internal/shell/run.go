package shell

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/nodebudget"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/output"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

const DefaultLimitBytes int64 = output.DefaultInlineTailBytes
const DefaultSpillThresholdBytes int64 = 1024 * 1024
const DefaultTimeout = 300 * time.Second

type Request struct {
	OutputKey            []byte                           `json:"-"`
	SealedStreamLimit    int64                            `json:"-"`
	WithholdOutput       bool                             `json:"-"`
	MaskChunk            func(string, bool) (string, int) `json:"-"`
	ReceiptRedaction     *receiptredaction.Policy         `json:"-"`
	Cmd                  string                           `json:"cmd,omitempty"`
	Argv                 []string                         `json:"argv,omitempty"`
	Stdin                string                           `json:"stdin,omitempty"`
	TraceID              string                           `json:"trace_id,omitempty"`
	TraceParent          string                           `json:"traceparent,omitempty"`
	Env                  map[string]string                `json:"env,omitempty"`
	Cwd                  string                           `json:"cwd,omitempty"`
	Timeout              int                              `json:"timeout,omitempty"`
	SpillDir             string                           `json:"spill_dir,omitempty"`
	Background           bool                             `json:"background,omitempty"`
	RunAsUser            string                           `json:"run_as_user,omitempty"`
	User                 string                           `json:"user,omitempty"`
	DefaultUser          string                           `json:"-"`
	DefaultCwd           string                           `json:"-"`
	OnStarted            func(int) error                  `json:"-"`
	InheritedEnvironment []string                         `json:"-"` // protected worker bootstrap only
	// SealedSpill opens the encrypted file for a stream that outgrows the inline
	// limit. The result then carries raw streams for FinishSealed, never for a
	// client, and nothing reaches the disk in the clear.
	SealedSpill func(stream string) (io.WriteCloser, error) `json:"-"`
}

type Result struct {
	ProtectedStreams map[string][]byte `json:"-"`
	ReturnCode       int               `json:"returncode"`
	Stdout           string            `json:"stdout"`
	Stderr           string            `json:"stderr"`
	Error            string            `json:"error,omitempty"`
	TimedOut         bool              `json:"timed_out,omitempty"`
	DurationMS       int64             `json:"duration_ms"`
	Cwd              string            `json:"cwd_effective,omitempty"`
	RunAsUser        string            `json:"run_as_user,omitempty"`
	Spilled          bool              `json:"_spilled,omitempty"`
	Truncated        bool              `json:"truncated,omitempty"`
	StdoutPath       string            `json:"stdout_path,omitempty"`
	StderrPath       string            `json:"stderr_path,omitempty"`
	StdoutBytes      int64             `json:"stdout_bytes,omitempty"`
	StderrBytes      int64             `json:"stderr_bytes,omitempty"`
	StdoutBase64     string            `json:"stdout_base64,omitempty"`
	Files            []string          `json:"files,omitempty"`
}

// stdoutTailRawBytes reports whether the captured stdout tail needs an
// exact byte copy alongside its JSON string form. Terminal control characters
// (including CSI-style escape sequences) survive JSON transport but are
// visually swallowed by terminals rendering the string, and invalid UTF-8
// bytes are replaced by U+FFFD during JSON string encoding; the base64 copy
// keeps the original bytes verifiable.
func stdoutTailRawBytes(tail string) ([]byte, bool) {
	if !utf8.ValidString(tail) {
		return []byte(tail), true
	}
	for i := 0; i < len(tail); i++ {
		b := tail[i]
		if (b < 0x20 && b != '\n' && b != '\r' && b != '\t') || b == 0x7f {
			return []byte(tail), true
		}
	}
	return nil, false
}

type Event struct {
	Type       string `json:"type"`
	Stream     string `json:"stream,omitempty"`
	Data       string `json:"data,omitempty"`
	ReturnCode int    `json:"returncode,omitempty"`
	Error      string `json:"error,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	Seq        int64  `json:"seq,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
}

func Run(ctx context.Context, req Request, limitBytes int64) Result {
	res, _ := runInternal(ctx, req, limitBytes, nil)
	return res
}

func RunLive(ctx context.Context, req Request, limitBytes int64, emit func(Event)) Result {
	res, _ := runInternal(ctx, req, limitBytes, emit)
	return res
}

func runInternal(ctx context.Context, req Request, limitBytes int64, emit func(Event)) (Result, error) {
	// TODO: wire SnapshotDir/Restore here (see fsmeta.go). Snapshot cwd's
	// file metadata before cmd.Start() and Restore() in a defer so metadata
	// is repaired on every exit path (success, error, timeout).
	started := time.Now()
	if limitBytes <= 0 {
		limitBytes = DefaultLimitBytes
	}
	if err := ValidateCommandSpec(req); err != nil {
		return Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}, err
	}
	if err := validateEnvironment(req.Env); err != nil {
		return Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}, err
	}
	if err := checkSelfServiceControl(req); err != nil {
		return Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}, err
	}
	timeout := DefaultTimeout
	if req.Timeout > 0 {
		timeout = time.Duration(req.Timeout) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ImplicitRootExecutionError(req); err != nil {
		return Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}, err
	}

	if req.Argv != nil {
		user, explicit := targetRunUser(req)
		if useAndroidShizuku(req, user, explicit) {
			err := errors.New("native argv cannot use Android Shizuku; use a supported direct executor or explicit cmd")
			return Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}, err
		}
	}
	cmd, runAsUser := buildCommand(ctx, req)
	if req.Cwd != "" {
		cmd.Dir = req.Cwd
	} else if req.DefaultCwd != "" {
		cmd.Dir = req.DefaultCwd
	}
	env := os.Environ()
	if req.InheritedEnvironment != nil {
		env = append([]string(nil), req.InheritedEnvironment...)
	}
	for k, v := range req.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if req.Stdin != "" {
		// Source/data is passed as standard input; never interpolated into a shell command.
		cmd.Stdin = strings.NewReader(req.Stdin)
	}
	setProcessGroup(cmd)

	spillDir := req.SpillDir
	if spillDir == "" {
		spillDir = filepath.Join(os.TempDir(), "shellmcp-go-spool")
	}
	spoolID := fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
	stdoutPath := filepath.Join(spillDir, spoolID+".stdout")
	stderrPath := filepath.Join(spillDir, spoolID+".stderr")
	// os/exec drains the two pipes concurrently; serialize each complete frame.
	if emit != nil {
		var frames sync.Mutex
		send := emit
		emit = func(e Event) { frames.Lock(); defer frames.Unlock(); send(e) }
	}
	makeCapture := newCapture
	inlineLimit := limitBytes
	if req.SealedSpill != nil {
		makeCapture = sealedCapture(req.SealedSpill)
	}
	if len(req.OutputKey) != 0 {
		// Only the issuing Hub may turn a sealed receipt into readable output.
		makeCapture = memoryCapture
		limitBytes = max(inlineLimit, min(req.SealedStreamLimit, receiptredaction.MaxSealedStream))
	}
	stdout, err := makeCapture(limitBytes, stdoutPath, emit, "stdout")
	if err != nil {
		res := Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}
		return res, err
	}
	defer stdout.Close()
	stderr, err := makeCapture(limitBytes, stderrPath, emit, "stderr")
	if err != nil {
		res := Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}
		return res, err
	}
	defer stderr.Close()

	stdout.mask, stderr.mask = req.MaskChunk, req.MaskChunk
	// nil connects each descriptor directly to the null device, before capture.
	if !req.WithholdOutput {
		cmd.Stdout = stdout
		cmd.Stderr = stderr
	}

	if err := nodebudget.Start(cmd); err != nil {
		res := Result{ReturnCode: -1, Error: err.Error(), DurationMS: time.Since(started).Milliseconds()}
		return res, err
	}
	var startAuditErr error
	if req.OnStarted != nil {
		startAuditErr = req.OnStarted(cmd.Process.Pid)
	}

	// exec.CommandContext terminates only the immediate process. Watch the
	// context separately and kill the whole process group immediately so a
	// child holding stdout/stderr cannot keep Wait blocked or survive cancel.
	processDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killProcessGroup(cmd)
		case <-processDone:
		}
	}()
	waitErr := cmd.Wait()
	close(processDone)
	if err := errors.Join(stdout.flush(), stderr.flush()); err != nil {
		waitErr = err
	}
	if ctx.Err() != nil {
		killProcessGroup(cmd)
	}

	rc := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			rc = exitErr.ExitCode()
		} else {
			rc = -1
		}
	}
	cwd := cmd.Dir
	if cwd == "" {
		cwd, _ = os.Getwd()
	} else if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	res := Result{ReturnCode: rc, Stdout: stdout.Tail(), Stderr: stderr.Tail(), StdoutBytes: stdout.Total(), StderrBytes: stderr.Total(), DurationMS: time.Since(started).Milliseconds(), Cwd: cwd, RunAsUser: runAsUser}
	if raw, include := stdoutTailRawBytes(res.Stdout); include {
		res.StdoutBase64 = base64.StdEncoding.EncodeToString(raw)
	}
	stdoutSpilled := stdout.Spilled()
	stderrSpilled := stderr.Spilled()
	_ = stdout.Close()
	_ = stderr.Close()
	if req.SealedSpill != nil {
		// JSON would damage raw bytes, so the text copies stay out.
		res.Stdout, res.StdoutBase64, res.Stderr = "", "", ""
		res.ProtectedStreams = make(map[string][]byte)
		for _, stream := range []*capture{stdout, stderr} {
			if !stream.Spilled() {
				res.ProtectedStreams[stream.name] = stream.buf.Bytes()
			}
		}
	}
	if len(req.OutputKey) != 0 {
		for _, stream := range []*capture{stdout, stderr} {
			if stream.Total() > inlineLimit && !stream.Spilled() {
				if res.ProtectedStreams == nil {
					res.ProtectedStreams = make(map[string][]byte)
				}
				res.ProtectedStreams[stream.name] = stream.buf.Bytes()
			}
		}
		stdoutSpilled, stderrSpilled = stdout.Total() > inlineLimit, stderr.Total() > inlineLimit
		// A tail alone can expose a fragment of a secret across the cutoff.
		res.Truncated = stdoutSpilled || stderrSpilled
		if stdoutSpilled {
			res.Stdout, res.StdoutBase64 = "<output withheld>", ""
		}
		if stderrSpilled {
			res.Stderr = "<output withheld>"
		}
		stdoutSpilled, stderrSpilled = false, false
	}
	if !stdoutSpilled && stdout.Path() != "" {
		_ = os.Remove(stdout.Path())
	}
	if !stderrSpilled && stderr.Path() != "" {
		_ = os.Remove(stderr.Path())
	}
	res.setSpills(stdoutSpilled, stderrSpilled, stdout.Path(), stderr.Path())
	if ctx.Err() == context.DeadlineExceeded {
		res.Error = "timeout"
		res.TimedOut = true
		if res.ReturnCode == 0 {
			res.ReturnCode = -1
		}
	} else if ctx.Err() == context.Canceled {
		res.Error = "cancelled"
		if res.ReturnCode == 0 {
			res.ReturnCode = -1
		}
	} else if waitErr != nil && rc == -1 {
		res.Error = waitErr.Error()
	}
	if startAuditErr != nil {
		res.Error = strings.TrimSpace(res.Error + "; process started; execution audit write failed")
	}
	if req.MaskChunk != nil {
		res.Error, _ = req.MaskChunk(res.Error, true)
		res.Cwd, _ = req.MaskChunk(res.Cwd, true)
		res.RunAsUser, _ = req.MaskChunk(res.RunAsUser, true)
	}
	if emit != nil {
		b, _ := json.Marshal(res)
		emit(Event{Type: "exit", ReturnCode: res.ReturnCode, Error: res.Error, TimedOut: res.TimedOut, Data: string(b)})
	}
	return res, nil
}

func (res *Result) setSpills(stdout, stderr bool, stdoutPath, stderrPath string) {
	res.Spilled, res.StdoutPath, res.StderrPath, res.Files = stdout || stderr, "", "", make([]string, 0, 2)
	if stdout {
		res.StdoutPath = stdoutPath
		res.Files = append(res.Files, stdoutPath)
	}
	if stderr {
		res.StderrPath = stderrPath
		res.Files = append(res.Files, stderrPath)
	}
}

// FinishSealed turns the result of a SealedSpill run into the ordinary one:
// the streams pass the same mask, tail and plain spill file as in Run. open
// reads back a stream that was spilled. Repeating it gives the same files.
func FinishSealed(res Result, limit int64, spillDir string, mask func(string, bool) (string, int), open func(stream string) (io.ReadCloser, error)) (Result, error) {
	raw := res.ProtectedStreams
	res.ProtectedStreams = nil
	streams := make(map[string]*capture, 2)
	for name, sealedPath := range map[string]string{"stdout": res.StdoutPath, "stderr": res.StderrPath} {
		path := sealedPath
		if path == "" {
			// The mask can lengthen a stream that fitted before.
			path = filepath.Join(spillDir, fmt.Sprintf("%d-%d.%s", time.Now().UnixNano(), os.Getpid(), name))
		}
		c, _ := sealedCapture(func(string) (io.WriteCloser, error) {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return nil, err
			}
			return os.Create(path)
		})(limit, path, nil, name)
		c.mask = mask
		source := io.NopCloser(bytes.NewReader(raw[name]))
		if sealedPath != "" {
			var err error
			if source, err = open(name); err != nil {
				return res, err
			}
		}
		_, err := io.Copy(c, source)
		err = errors.Join(err, source.Close(), c.flush(), c.Close())
		if err != nil {
			return res, err
		}
		streams[name] = c
	}
	stdout, stderr := streams["stdout"], streams["stderr"]
	res.Stdout, res.Stderr, res.StdoutBytes, res.StderrBytes = stdout.Tail(), stderr.Tail(), stdout.Total(), stderr.Total()
	res.StdoutBase64 = ""
	if raw, include := stdoutTailRawBytes(res.Stdout); include {
		res.StdoutBase64 = base64.StdEncoding.EncodeToString(raw)
	}
	res.setSpills(stdout.Spilled(), stderr.Spilled(), stdout.Path(), stderr.Path())
	if mask != nil {
		res.Error, _ = mask(res.Error, true)
		res.Cwd, _ = mask(res.Cwd, true)
		res.RunAsUser, _ = mask(res.RunAsUser, true)
	}
	return res, nil
}

type capture struct {
	// open, when set, creates the file only once the stream outgrows limit.
	open    func() (io.WriteCloser, error)
	mask    func(string, bool) (string, int)
	pending string
	limit   int64
	buf     bytes.Buffer
	path    string
	file    io.WriteCloser
	total   int64
	seq     int64
	emit    func(Event)
	name    string
	mu      sync.Mutex
}

func memoryCapture(limit int64, path string, _ func(Event), name string) (*capture, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	return &capture{limit: limit, name: name}, nil
}

func sealedCapture(open func(string) (io.WriteCloser, error)) func(int64, string, func(Event), string) (*capture, error) {
	return func(limit int64, path string, emit func(Event), name string) (*capture, error) {
		return &capture{limit: limit, path: path, emit: emit, name: name, open: func() (io.WriteCloser, error) { return open(name) }}, nil
	}
}

func newCapture(limit int64, path string, emit func(Event), name string) (*capture, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	openOutputs.Store(filepath.Base(path), true)
	return &capture{limit: limit, path: path, file: f, emit: emit, name: name}, nil
}

// openOutputs names the output files that commands of this process still write.
var openOutputs sync.Map

// OutputOpen reports whether a running command writes this output file.
func OutputOpen(name string) bool {
	_, open := openOutputs.Load(name)
	return open
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if c.mask != nil {
		input := c.pending + string(p)
		safe, used := c.mask(input, false)
		c.pending = strings.Clone(input[used:])
		p = []byte(safe)
	}
	return n, c.publish(p)
}

func (c *capture) flush() error {
	if c.pending == "" {
		return nil
	}
	safe, _ := c.mask(c.pending, true)
	c.pending = ""
	return c.publish([]byte(safe))
}

func (c *capture) publish(p []byte) error {
	n := len(p)
	var err error
	if c.open != nil && c.total+int64(n) > c.limit {
		open := c.open
		c.open = nil
		if c.file, err = open(); err != nil {
			c.file = nil
			return err
		}
		// Up to here the buffer held the whole stream.
		if _, err = c.file.Write(c.buf.Bytes()); err != nil {
			return err
		}
	}
	if c.file != nil {
		_, err = c.file.Write(p)
	}
	c.total += int64(n)
	if c.limit > 0 {
		if int64(len(p)) >= c.limit {
			c.buf.Reset()
			c.buf.Write(p[int64(len(p))-c.limit:])
		} else {
			c.buf.Write(p)
			over := int64(c.buf.Len()) - c.limit
			if over > 0 {
				b := c.buf.Bytes()
				kept := append([]byte(nil), b[over:]...)
				c.buf.Reset()
				c.buf.Write(kept)
			}
		}
	}
	if c.emit != nil && n > 0 {
		c.seq++
		c.emit(Event{Type: "chunk", Stream: c.name, Data: string(p), Seq: c.seq, Offset: c.total})
	}
	return err
}

func (c *capture) Tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}
func (c *capture) Path() string { return c.path }
func (c *capture) Total() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}
func (c *capture) Spilled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total > c.limit
}
func (c *capture) Close() error {
	if c.file == nil {
		return nil
	}
	file := c.file
	c.file = nil
	openOutputs.Delete(filepath.Base(c.path))
	return file.Close()
}

var sudoTokenRE = regexp.MustCompile(`(^|[^A-Za-z0-9_./-])sudo([^A-Za-z0-9_-]|$)`)

func commandMentionsSudo(cmd string) bool {
	return sudoTokenRE.MatchString(cmd)
}

const MaxArgvCount = 256
const MaxArgvBytes = 1 << 20
const MaxStdinBytes = 1 << 20

// ValidateCommandSpec rejects ambiguous and malformed input before a process
// or background job is created. An argv request is executed directly, without
// ever being interpolated into a shell source string.
func ValidateCommandSpec(req Request) error {
	if len(req.Stdin) > MaxStdinBytes || strings.ContainsRune(req.Stdin, '\x00') || !utf8.ValidString(req.Stdin) {
		return fmt.Errorf("stdin must be valid UTF-8 without NUL, up to %d bytes", MaxStdinBytes)
	}
	if req.Argv != nil {
		if req.Cmd != "" {
			return errors.New("shell_exec requires exactly one of cmd or argv")
		}
		if len(req.Argv) == 0 || len(req.Argv) > MaxArgvCount {
			return fmt.Errorf("argv must contain 1..%d elements", MaxArgvCount)
		}
		bytes := 0
		for i, arg := range req.Argv {
			if strings.ContainsRune(arg, '\x00') || !utf8.ValidString(arg) {
				return fmt.Errorf("argv[%d] contains NUL or invalid UTF-8", i)
			}
			if i == 0 && strings.TrimSpace(arg) == "" {
				return errors.New("argv[0] must be a nonempty executable")
			}
			bytes += len(arg)
			if bytes > MaxArgvBytes {
				return fmt.Errorf("argv exceeds %d bytes", MaxArgvBytes)
			}
		}
		return nil
	}
	if strings.TrimSpace(req.Cmd) == "" {
		return errors.New("empty cmd")
	}
	if strings.ContainsRune(req.Cmd, '\x00') || !utf8.ValidString(req.Cmd) {
		return errors.New("cmd contains NUL or invalid UTF-8")
	}
	return nil
}

func requestMentionsSudo(req Request) bool {
	if req.Argv != nil {
		return len(req.Argv) > 0 && filepath.Base(req.Argv[0]) == "sudo"
	}
	return commandMentionsSudo(req.Cmd)
}

func targetRunUser(req Request) (string, bool) {
	if req.RunAsUser != "" {
		return req.RunAsUser, true
	}
	if req.User != "" {
		return req.User, true
	}
	if req.DefaultUser != "" && !requestMentionsSudo(req) {
		return req.DefaultUser, false
	}
	return "", false
}

func ImplicitRootExecutionError(req Request) error {
	// A system service is often launched as root so it can serve privileged
	// maintenance requests. Ordinary commands must not silently inherit that
	// identity and leave root-owned files in a user's workspace.
	if runtime.GOOS != "windows" && os.Geteuid() == 0 && req.DefaultUser == "" && req.RunAsUser == "" && req.User == "" && !requestMentionsSudo(req) {
		return errors.New("root shellmcp requires SHELLMCP_DEFAULT_USER for ordinary commands; use run_as_user=root or sudo explicitly for privileged commands")
	}
	return nil
}

func TargetRunUser(req Request) (string, bool) { return targetRunUser(req) }

func buildCommand(ctx context.Context, req Request) (*exec.Cmd, string) {
	user, explicit := targetRunUser(req)
	if useAndroidShizuku(req, user, explicit) {
		return exec.CommandContext(ctx, shizukuRishPath(req), "-c", stripLeadingSudo(req.Cmd)), "shizuku"
	}
	if runtime.GOOS != "windows" && user != "" && user != "root" && (explicit || os.Geteuid() == 0) {
		arguments := []string{"-H"}
		environmentNames := make([]string, 0, len(req.Env))
		for name := range req.Env {
			environmentNames = append(environmentNames, name)
		}
		sort.Strings(environmentNames)
		if len(environmentNames) > 0 {
			arguments = append(arguments, "--preserve-env="+strings.Join(environmentNames, ","))
		}
		arguments = append(arguments, "-u", user, "--")
		if req.Argv != nil {
			arguments = append(arguments, req.Argv...)
		} else {
			arguments = append(arguments, shellName(), shellArg(), req.Cmd)
		}
		return exec.CommandContext(ctx, "sudo", arguments...), user
	}
	if req.Argv != nil {
		return exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...), ""
	}
	return exec.CommandContext(ctx, shellName(), shellArg(), req.Cmd), ""
}

func validateEnvironment(environment map[string]string) error {
	for name, value := range environment {
		if name == "" || !((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z') || name[0] == '_') {
			return fmt.Errorf("invalid environment variable name %q", name)
		}
		for index := 1; index < len(name); index++ {
			character := name[index]
			if (character < 'A' || character > 'Z') && (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '_' {
				return fmt.Errorf("invalid environment variable name %q", name)
			}
		}
		if strings.ContainsRune(value, '\x00') {
			return fmt.Errorf("environment variable %q contains a null byte", name)
		}
	}
	return nil
}

func envFromReq(req Request, key string) string {
	if req.Env != nil {
		if v, ok := req.Env[key]; ok {
			return v
		}
	}
	return os.Getenv(key)
}

func androidPrivilegeMode(req Request) string {
	mode := strings.ToLower(strings.TrimSpace(envFromReq(req, "SHELLMCP_ANDROID_PRIVILEGE")))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(envFromReq(req, "SHELLMCP_PRIVILEGE_MODE")))
	}
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "1", "true", "yes", "on", "rish":
		return "shizuku"
	}
	return mode
}

func shizukuRishPath(req Request) string {
	if p := strings.TrimSpace(envFromReq(req, "SHELLMCP_SHIZUKU_RISH")); p != "" {
		return p
	}
	if p := strings.TrimSpace(envFromReq(req, "SHIZUKU_RISH")); p != "" {
		return p
	}
	return "rish"
}

func useAndroidShizuku(req Request, user string, explicit bool) bool {
	if runtime.GOOS != "android" {
		return false
	}
	wantPrivileged := (explicit && (user == "root" || user == "shizuku")) || commandMentionsSudo(req.Cmd)
	mode := androidPrivilegeMode(req)
	switch mode {
	case "auto":
		return wantPrivileged && shizukuRishAvailable(req)
	case "auto-all":
		return shizukuRishAvailable(req)
	case "shizuku-all", "rish-all", "all":
		return true
	case "shizuku", "rish":
		return wantPrivileged
	default:
		return false
	}
}

func shizukuRishAvailable(req Request) bool {
	path := shizukuRishPath(req)
	if strings.Contains(path, string(os.PathSeparator)) {
		st, err := os.Stat(path)
		return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
	}
	_, err := exec.LookPath(path)
	return err == nil
}

func stripLeadingSudo(cmd string) string {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "sudo" {
		return "true"
	}
	if !strings.HasPrefix(trimmed, "sudo ") {
		return cmd
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 || fields[0] != "sudo" {
		return cmd
	}
	i := 1
	for i < len(fields) {
		switch fields[i] {
		case "-n", "-E", "-H", "-S", "--":
			i++
			continue
		}
		if strings.HasPrefix(fields[i], "-") {
			i++
			continue
		}
		break
	}
	if i >= len(fields) {
		return "true"
	}
	return strings.Join(fields[i:], " ")
}

func shellName() string {
	return shellNameForGOOS(runtime.GOOS)
}

func shellNameForGOOS(goos string) string {
	if goos == "windows" {
		return "cmd"
	}
	if goos == "android" {
		if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
			return sh
		}
		if prefix := strings.TrimSpace(os.Getenv("PREFIX")); prefix != "" {
			candidate := filepath.Join(prefix, "bin", "bash")
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				return candidate
			}
		}
		return "/system/bin/sh"
	}
	return "/bin/bash"
}
func shellArg() string {
	if runtime.GOOS == "windows" {
		return "/C"
	}
	return "-c"
}
