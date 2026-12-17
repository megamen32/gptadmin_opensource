package hub

import (
	"github.com/megamen32/gptadmin/bezhook/publisher"
	"net/http"
)

const exposureSessionCookieName = publisher.SessionCookieName

// stripExposureCredentials removes viewer credentials from the outbound request.
func stripExposureCredentials(req *http.Request) {
	publisher.StripCredentials(req, adminSessionCookieName)
}
