package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/update"
)

func TestAndroidNativeSelfRepairReexec(t *testing.T) {
	const envKey = "SHELLMCP_TEST_ANDROID_REEXEC_COPY"
	marker := []byte("ANDROID-NATIVE-NEXT-RELEASE-FIXTURE")
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := os.Getenv(envKey)
	if child != "" && path != child {
		t.Fatalf("refusing to update executable outside the isolated fixture: %q", path)
	}
	live, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if child == "" {
		copyPath := filepath.Join(t.TempDir(), "isolated-shellmcp")
		if err := os.WriteFile(copyPath, live, 0700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, copyPath, "-test.run=^TestAndroidNativeSelfRepairReexec$", "-test.v")
		cmd.Env = append(os.Environ(), envKey+"="+copyPath)
		var transcript bytes.Buffer
		cmd.Stdout, cmd.Stderr = &transcript, &transcript
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		if err := cmd.Wait(); err != nil {
			t.Fatalf("native update process: %v\n%s", err, &transcript)
		}
		if !strings.Contains(transcript.String(), fmt.Sprintf("restarted-v1250 pid=%d", pid)) {
			t.Fatalf("selected package did not replace the original process from the same PID:\n%s", &transcript)
		}
		return
	}
	if bytes.HasSuffix(live, marker) {
		fmt.Printf("restarted-v1250 pid=%d\n", os.Getpid())
		return
	}

	next := append(live, marker...)
	var asset bytes.Buffer
	gzipWriter := gzip.NewWriter(&asset)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: "bin/shellmcp", Mode: 0700, Size: int64(len(next))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarWriter.Write(next); err != nil {
		t.Fatal(err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	name, err := update.GitHubAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	checksum := fmt.Sprintf("%x  %s\n", sha256.Sum256(asset.Bytes()), name)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = successorTransport(func(r *http.Request) (*http.Response, error) {
		var body io.Reader
		switch r.URL.Path {
		case "/repos/owner/repo/releases":
			body = strings.NewReader(`[{"tag_name":"v1251","name":"Bez Hands v1251","draft":false,"prerelease":false,"published_at":"2026-12-18T19:00:00Z"},{"tag_name":"v1249","name":"Bez Hands v1249","draft":false,"prerelease":false,"published_at":"2026-12-18T19:00:00Z"},{"tag_name":"v1250","name":"Bez Hands v1250","draft":false,"prerelease":false,"published_at":"2026-12-18T19:00:00Z"}]`)
		case "/owner/repo/releases/download/v1250/gptadmin-checksums.txt":
			body = strings.NewReader(checksum)
		case "/owner/repo/releases/download/v1250/" + name:
			body = bytes.NewReader(asset.Bytes())
		default:
			return nil, fmt.Errorf("unexpected release request: %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body), Request: r}, nil
	})
	BuildVersion = "1249"
	t.Setenv("SHELLMCP_SELF_REPAIR_DISABLE", "")
	t.Setenv("SHELLMCP_SELF_REPAIR_REEXEC", "")
	server := &Server{}
	server.applyHubRuntimeSettings(map[string]any{"self_repair_enabled": true, "desired_build_version": 1251, "release_repo": "owner/repo"})
	deadline := time.Now().Add(12 * time.Second)
	for server.selfRepairBusy.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("native updater returned without a 1250 re-exec: %v", server.selfRepairState.Load())
}
