//go:build linux || darwin

package server

import (
	"context"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

// The intent is committed before the service manager is called. Invocation
// is not known at this point; the boot and unique intended unit are bound.
type detachedWorkerIntent struct {
	Request              shell.Request
	InheritedEnvironment []string
	DefaultUser          string
	DefaultCwd           string
	OutputKey            []byte
	SealedStreamLimit    int64
	WithholdOutput       bool
	ReceiptRedaction     *receiptredaction.Policy
	Origin               map[string]any
	Confinement          map[string]string
	Umask                int
	HasUmask             bool
	Limits               map[string][2]uint64 `json:",omitempty"`
	// LocalOutput: the Node that started the command masks its output itself.
	LocalOutput bool            `json:",omitempty"`
	StartMask   json.RawMessage `json:",omitempty"`
}

func (s *Server) stageDetachedWorkerIntent(root *os.Root, planned workerRunIdentity, req shell.Request, origin map[string]any) error {
	if err := s.validateDetachedWorkerPayload(req); err != nil {
		return err
	}
	a, err := s.handoffCipher()
	if err != nil {
		return err
	}
	// systemd user services do not share the daemon's inherited environment
	// or current directory. Preserve both in encrypted executor-owned state.
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	effective := req.Cwd
	if effective == "" {
		effective = req.DefaultCwd
	}
	if effective == "" {
		effective = cwd
	} else if !filepath.IsAbs(effective) {
		// Avoid lexical cleaning, which can change symlink/parent semantics.
		effective = cwd + string(os.PathSeparator) + effective
	}
	req.Cwd = effective
	if req.SpillDir != "" && !filepath.IsAbs(req.SpillDir) {
		req.SpillDir = cwd + string(os.PathSeparator) + req.SpillDir
	}
	p := detachedWorkerIntent{Request: req, InheritedEnvironment: os.Environ(), DefaultUser: req.DefaultUser, DefaultCwd: req.DefaultCwd, OutputKey: req.OutputKey,
		SealedStreamLimit: req.SealedStreamLimit, WithholdOutput: req.WithholdOutput, ReceiptRedaction: req.ReceiptRedaction, Origin: origin, Confinement: workerConfinement()}
	p.Umask, p.HasUmask = currentUmask()
	p.Limits = commandResourceLimits()
	if p.LocalOutput = s.masksLocally(req); p.LocalOutput {
		// Without its mask the output is not readable later. The ordinary path
		// refuses such a command before it starts.
		if p.StartMask, err = s.localOutputStart(planned.Job); err != nil {
			return err
		}
		defer clear(p.StartMask)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	defer clear(raw)
	frame, err := sealWorkerFrame(a, workerIntentFrame, planned, raw)
	if err != nil {
		return err
	}
	return commitWorkerFrame(root, "intent.sealed", frame)
}

func (s *Server) openDetachedWorkerIntent(root *os.Root, a cipher.AEAD, run workerRunIdentity) (detachedWorkerIntent, error) {
	var p detachedWorkerIntent
	run.Invocation = ""
	data, err := readWorkerFrame(root, "intent.sealed")
	if err != nil {
		return p, err
	}
	raw, err := openWorkerFrame(a, workerIntentFrame, run, data)
	if err != nil {
		return p, err
	}
	defer clear(raw)
	err = json.Unmarshal(raw, &p)
	return p, err
}

var errWorkerConfinement = errors.New("detached worker limits differ from the executor")

// adoptWorkerEnvironment makes program lookup behave as it does in the daemon.
// The command itself receives the original list, not this process's copy.
func adoptWorkerEnvironment(entries []string) {
	for _, entry := range entries {
		if name, value, ok := strings.Cut(entry, "="); ok && name != "" && name != "INVOCATION_ID" {
			_ = os.Setenv(name, value)
		}
	}
}

// A launcher must obtain actual from the trusted process supervisor for this
// worker, never from a network request. The effect requires a matching parent
// intent plus the immutable first-writer launch claim.
func (s *Server) executeStagedDetachedWorker(ctx context.Context, root *os.Root, actual workerRunIdentity) error {
	if !actual.complete() {
		return errors.New("unverified worker invocation")
	}
	planned := actual
	planned.Invocation = ""
	a, err := s.handoffCipher()
	if err != nil {
		return err
	}
	p, err := s.openDetachedWorkerIntent(root, a, actual)
	if err != nil {
		return err
	}
	if len(p.Confinement) != 0 && !maps.Equal(p.Confinement, workerConfinement()) {
		// Give the command back to the daemon instead of running it with other rights.
		return errors.Join(errWorkerConfinement, fenceDetachedWorkerLaunch(root, a, planned))
	}
	if err := applyResourceLimits(p.Limits); err != nil {
		return errors.Join(errWorkerConfinement, err, fenceDetachedWorkerLaunch(root, a, planned))
	}
	if p.HasUmask {
		applyUmask(p.Umask)
	}
	adoptWorkerEnvironment(p.InheritedEnvironment)
	req := p.Request
	req.DefaultUser, req.DefaultCwd = p.DefaultUser, p.DefaultCwd
	req.OutputKey, req.SealedStreamLimit, req.WithholdOutput = p.OutputKey, p.SealedStreamLimit, p.WithholdOutput
	req.ReceiptRedaction = p.ReceiptRedaction
	req.InheritedEnvironment = p.InheritedEnvironment
	if p.LocalOutput {
		req.SealedSpill = func(stream string) (io.WriteCloser, error) { return createWorkerSpool(root, a, actual, stream) }
		req.ReceiptRedaction = nil // follows the mask, in openLocalOutput
	}
	return s.executeDetachedWorker(ctx, root, actual, req, p.Origin)
}
