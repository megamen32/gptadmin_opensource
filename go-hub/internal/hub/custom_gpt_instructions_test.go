package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCustomGPTInstructionsEmbeddedFallback(t *testing.T) {
	source, err := os.ReadFile("../../../public/custom-gpt-instructions.md")
	if err != nil || len(source) == 0 || string(source) != embeddedCustomGPTInstructions {
		t.Fatalf("embedded instructions do not match the public source: %v", err)
	}
	dir := t.TempDir()
	s := New(Config{ConfigDir: t.TempDir(), PublicDir: dir})
	defer s.Close()
	w := httptest.NewRecorder()
	s.actionsInstructions(w, httptest.NewRequest(http.MethodGet, "/actions/instructions.md", nil))
	if w.Code != http.StatusOK || w.Body.String() != string(source) || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/markdown") {
		t.Fatal("missing public document must serve the embedded version")
	}
	if err := os.WriteFile(filepath.Join(dir, "custom-gpt-instructions.md"), []byte("# Local document"), 0600); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.actionsInstructions(w, httptest.NewRequest(http.MethodGet, "/actions/instructions.md", nil))
	if w.Code != http.StatusOK || w.Body.String() != "# Local document" {
		t.Fatal("existing public document must take precedence")
	}
}
