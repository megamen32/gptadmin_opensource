package server

import (
	"bytes"
	"context"
	"encoding/json"
	"runtime"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func TestV06NativeArgvCanonicalFixturePreservesACL(t *testing.T) {
	// This one restricted vector works with standard JSON encoders. It is not
	// a general JCS implementation or a signed production command decoder.
	const literal = "v06 <& café"
	const canonical = `{"argv":["printf","%s","v06 <& café"]}`
	args := map[string]any{"argv": []string{"printf", "%s", literal}}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(args); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.TrimSuffix(out.Bytes(), []byte("\n")), []byte(canonical)) {
		t.Fatal("native fixture bytes differ from the sender vector")
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(canonical), &decoded); err != nil {
		t.Fatal(err)
	}
	s := New(Config{Name: "v06-argv-fixture", LogLimit: 8192, ExecTimeout: 8, SpillDir: t.TempDir(), IdentityDir: t.TempDir(), DisableSelfUpdate: true})
	defer s.Close()
	ctx := context.Background()
	restricted := withFilesystemACL(ctx, &hub.FilesystemACL{Version: 1})
	if result, err := s.callMCPTool(restricted, "shell_exec", decoded); result != nil || err == nil ||
		err.Error() != "filesystem-bound callback does not permit shell_exec" {
		t.Fatalf("ordinary ShellMCP ACL unexpectedly changed: %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("positive literal printf invokes a POSIX fixture")
	}
	result, err := s.callMCPTool(ctx, "shell_exec", decoded)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var actual struct {
		Structured struct {
			Result struct {
				Stdout     string `json:"stdout"`
				ReturnCode int    `json:"returncode"`
			} `json:"result"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(encoded, &actual); err != nil || actual.Structured.Result.Stdout != literal || actual.Structured.Result.ReturnCode != 0 {
		t.Fatal("ordinary native tool changed literal output")
	}
}
