package hub

import "net/http"

// OAuth discovery is built from configuration alone, so every node serves its
// own copy: it needs no coordinator, no peer and no state lock.
const (
	oauthResourceMetadataPath = "/.well-known/oauth-protected-resource"
	oauthServerMetadataPath   = "/.well-known/oauth-authorization-server"
)

func oauthDiscoveryPath(path string) bool {
	return path == oauthResourceMetadataPath || path == oauthServerMetadataPath
}

func oauthDiscoveryRead(r *http.Request) bool {
	return oauthDiscoveryPath(r.URL.Path) && (r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions)
}
