package standalone

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/links"
	"github.com/megamen32/gptadmin/bezhook/publisher"
)

// `bezhook stop` runs in another process: it only removes the catalog file. An
// address that arrives before the owner notices must not bring the file back.
func TestAnAddressUpdateDoesNotUndoARevocation(t *testing.T) {
	for _, stopped := range []string{"while opening", "before the address changes"} {
		t.Run(stopped, func(t *testing.T) {
			catalog := links.Dir(filepath.Join(t.TempDir(), "links"))
			var link context.Context
			var move func(string)
			e := &Engine{Catalog: catalog, Adapter: "cloudflared", Open: func(ctx context.Context, g publisher.Grant, moved func(string)) (string, error) {
				link, move = ctx, moved
				if stopped == "while opening" && !catalog.Remove(g.ID) {
					t.Error("the opening link is not in the catalog")
				}
				return "one.example", nil
			}}
			defer e.Close()
			result, status := e.Call(map[string]any{"action": "create", "port": 3000, "private": false})
			if stopped == "while opening" {
				if status < 400 {
					t.Errorf("a revoked link was reported as open: %v", result)
				}
			} else {
				if status != 200 {
					t.Fatalf("create: %d %v", status, result)
				}
				if move("two.example"); catalog.List(time.Now())[result["id"].(string)].Address != "two.example" {
					t.Error("the new address of an open link is not recorded")
				}
				catalog.Remove(result["id"].(string))
				move("three.example")
			}
			if left := catalog.List(time.Now()); len(left) != 0 {
				t.Errorf("the revoked link came back: %v", left)
			}
			if link.Err() == nil {
				t.Error("the revoked link is still served")
			}
		})
	}
}
