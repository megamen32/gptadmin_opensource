//go:build linux || darwin

package server

import (
	"context"
	"encoding/json"
	"errors"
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
	data, err := readWorkerFrame(root, "intent.sealed")
	if err != nil {
		return err
	}
	raw, err := openWorkerFrame(a, workerIntentFrame, planned, data)
	if err != nil {
		return err
	}
	defer clear(raw)
	var p detachedWorkerIntent
	if err = json.Unmarshal(raw, &p); err != nil {
		return err
	}
	if len(p.Confinement) != 0 && !maps.Equal(p.Confinement, workerConfinement()) {
		// Give the command back to the daemon instead of running it with other rights.
		return errors.Join(errWorkerConfinement, fenceDetachedWorkerLaunch(root, a, planned))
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
	return s.executeDetachedWorker(ctx, root, actual, req, p.Origin)
}
