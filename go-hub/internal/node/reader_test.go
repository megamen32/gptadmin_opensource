package node

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/bezhook/readeridentity"
	"github.com/megamen32/gptadmin/go-hub/internal/hub"
)

func TestManagedReaderExplicitAndFailClosed(t *testing.T) {
	t.Setenv("BEZHANDS_MANAGED_READER_IDENTITY_DIR", "")
	if managedReaderStart(context.Background(), hub.Config{}) != nil {
		t.Fatal("Reader enabled by default")
	}
	dir := filepath.Join(t.TempDir(), "reader")
	t.Setenv("BEZHANDS_MANAGED_READER_IDENTITY_DIR", dir)
	start := managedReaderStart(context.Background(), hub.Config{})
	if start == nil {
		t.Fatal("explicit Reader was not selected")
	}
	if _, err := start(http.NotFoundHandler()); err == nil {
		t.Fatal("missing configured identity accepted")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("missing identity was created")
	}
	id, err := readeridentity.Prepare(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := start(http.NotFoundHandler()); err == nil {
		t.Fatal("different configured issuer accepted")
	}
	origin := "https://" + id.Label + ".t.became.bezrabotnyi.com"
	start = managedReaderStart(context.Background(), hub.Config{PublicOrigin: origin, MCPResource: origin, NodePublicURL: "https://other.invalid"})
	if _, err := start(http.NotFoundHandler()); err == nil {
		t.Fatal("different node public origin accepted")
	}
}
