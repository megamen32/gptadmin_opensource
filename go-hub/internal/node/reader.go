package node

import (
	"context"
	"net/http"
	"os"

	"github.com/megamen32/gptadmin/bezhook/managedreader"
	"github.com/megamen32/gptadmin/go-hub/internal/hub"
)

func managedReaderStart(ctx context.Context, cfg hub.Config) func(http.Handler) (func(), error) {
	dir := os.Getenv("BEZHANDS_MANAGED_READER_IDENTITY_DIR")
	if dir == "" {
		return nil
	}
	return func(handler http.Handler) (func(), error) {
		host, port, tlsName, err := readerRelay()
		if err != nil {
			return nil, err
		}
		return managedreader.Start(ctx, managedreader.Config{IdentityDir: dir, PublicOrigin: cfg.PublicOrigin, MCPResource: cfg.MCPResource, NodePublicURL: cfg.NodePublicURL, RelayHost: host, RelayPort: port, TLSName: tlsName}, handler)
	}
}
