//go:build gptadmin_v06_rehearsal && linux

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	rt "github.com/megamen32/gptadmin/go-shellmcp/runtime"
	"golang.org/x/sys/unix"
)

func consumeThroughPrivateMeshFixture(t *testing.T, ctx context.Context, valid privateOriginalOffer, consume func(context.Context, string, []byte) (rt.V06RehearsalResult, error)) (rt.V06RehearsalResult, error) {
	t.Helper()
	var zero rt.V06RehearsalResult
	root, err := os.MkdirTemp(os.Getenv("TMPDIR"), "v6-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(root)
	script, meshd, roster := os.Getenv("GPTADMIN_1261_MESH_FIXTURE"), os.Getenv("MESHD"), os.Getenv("MESH_ROSTER")
	if !filepath.IsAbs(script) || !filepath.IsAbs(meshd) || !filepath.IsAbs(roster) {
		return zero, fmt.Errorf("require explicit absolute fixture script and existing vetted tools")
	}
	makeKey := exec.CommandContext(ctx, roster, "keygen", "--key", filepath.Join(root, "origin.key"))
	makeKey.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + root}
	key, err := makeKey.Output()
	if err != nil {
		return zero, err
	}
	origin := strings.TrimSpace(string(key))
	if len(origin) != 64 {
		return zero, fmt.Errorf("invalid fresh fixture origin")
	}
	immutable := struct {
		ID       string `json:"id"`
		Envelope []byte `json:"envelope"`
	}{valid.ReceiptID, valid.Envelope}
	raw, err := json.Marshal(immutable)
	if err != nil {
		return zero, err
	}
	if err = os.WriteFile(filepath.Join(root, "message.json"), raw, 0600); err != nil {
		return zero, err
	}
	sinkPath := filepath.Join(root, "sink")
	sink, err := net.ListenUnix("unix", &net.UnixAddr{Name: sinkPath, Net: "unix"})
	if err != nil {
		return zero, err
	}
	defer sink.Close()
	if err = os.Chmod(sinkPath, 0600); err != nil {
		return zero, err
	}
	if err = sink.SetDeadline(time.Now().Add(14 * time.Second)); err != nil {
		return zero, err
	}
	childCtx, stop := context.WithTimeout(ctx, 22*time.Second)
	defer stop()
	child := exec.CommandContext(childCtx, "node", script)
	child.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + root, "MESH_BRIDGE_FIXTURE_ROOT=" + root, "MESH_BRIDGE_ORIGIN=" + origin, "MESHD=" + meshd, "MESH_ROSTER=" + roster}
	var output bytes.Buffer
	child.Stdout = &output
	child.Stderr = &output
	if err = child.Start(); err != nil {
		return zero, err
	}
	childDone := false
	defer func() {
		if !childDone {
			stop()
			_ = child.Wait()
		}
	}()
	conn, err := sink.AcceptUnix()
	if err != nil {
		return zero, err
	}
	defer conn.Close()
	// Authenticate the process on the local socket separately from the Iroh peer.
	control, err := conn.SyscallConn()
	if err != nil {
		return zero, err
	}
	var cred *unix.Ucred
	var credErr error
	if err = control.Control(func(fd uintptr) { cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return zero, err
	}
	pidRaw, pidErr := os.ReadFile(filepath.Join(root, "receiver.pid"))
	receiverPID, numErr := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if credErr != nil || pidErr != nil || numErr != nil || cred == nil || int(cred.Uid) != os.Getuid() || int(cred.Pid) != receiverPID {
		return zero, fmt.Errorf("private IPC was not reached by exact owned MeshD receiver")
	}
	if err = conn.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return zero, err
	}
	bounded := len(raw) + 4096
	data, err := io.ReadAll(io.LimitReader(conn, int64(bounded+1)))
	if err != nil || len(data) > bounded {
		return zero, fmt.Errorf("invalid bounded fixture request")
	}
	var body struct {
		Peer string
		Body struct {
			ID       string
			Envelope []byte
		}
	}
	if json.Unmarshal(data, &body) != nil || body.Peer != origin || body.Body.ID != immutable.ID || !bytes.Equal(body.Body.Envelope, immutable.Envelope) {
		return zero, fmt.Errorf("named service delivered wrong authenticated operation")
	}
	t.Log("1261 bridge stage: verified MeshD origin and exact local receiving process")
	result, err := consume(ctx, immutable.ID, immutable.Envelope)
	// The receiving application deliberately does not write a response.
	_ = conn.Close()
	childErr := child.Wait()
	childDone = true
	if childErr != nil || !strings.Contains(output.String(), "Named-service caller did not receive the first response") {
		return zero, fmt.Errorf("fixture caller did not prove response loss: %v", childErr)
	}
	if err != nil {
		return zero, err
	}
	t.Log("1261 bridge stage: original MeshD reply discarded")
	return result, nil
}
