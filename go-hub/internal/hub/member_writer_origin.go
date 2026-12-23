package hub

import (
	"net"
	"net/url"
	"strings"
)

// A configured seed is not an enrollment. It may override a stale physical
// origin only if an explicit physical IP pin and the enrolled control-source
// ID establish that it is the installation's writer route. Keep the legacy
// identity-first fallback for ordinary bootstrap and no-pin handoffs.
func effectiveMemberWriterOrigin(authMode, authSourceID, seed, connectTo, writerID, enrolledURL string) string {
	if candidate := pinnedMemberWriterOrigin(authMode, authSourceID, seed, connectTo, writerID); candidate != "" {
		return candidate
	}
	if enrolledURL != "" {
		return enrolledURL
	}
	return seed
}

func pinnedMemberWriterOrigin(authMode, authSourceID, seed, connectTo, writerID string) string {
	if authMode != "reader" || authSourceID == "" || authSourceID != writerID || net.ParseIP(connectTo) == nil {
		return ""
	}
	return validatedPinnedWriterOrigin(seed)
}

// Keep the authenticated quorum roster authoritative when it exists. An
// installation's physical pin may only accompany that same origin, never an
// unrelated voter; absent roster is the ordinary ordered-reader case.
func memberPinnedRouteApplies(pinned, advertised string) bool {
	return pinned != "" && (advertised == "" || strings.TrimSuffix(pinned, "/") == strings.TrimSuffix(advertised, "/"))
}

func validatedPinnedWriterOrigin(raw string) string {
	origin := strings.TrimSpace(raw)
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || u.Opaque != "" || u.RawPath != "" {
		return ""
	}
	// Match the installer's HTTPS/explicit-loopback trust boundary. Do not
	// broaden the remote queue proxy's existing HTTPS-only behavior.
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return ""
	}
	return strings.TrimSuffix(origin, "/")
}
