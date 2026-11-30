package hub

import "net/http"

const exposureSessionCookieName = "__Host-gptadmin-exposure"

// stripExposureCredentials removes viewer credentials from the outbound request.
func stripExposureCredentials(req *http.Request) {
	cookies := req.Cookies()
	req.Header.Del("Cookie")
	for _, cookie := range cookies {
		if cookie.Name != adminSessionCookieName && cookie.Name != exposureSessionCookieName {
			req.AddCookie(cookie)
		}
	}
}
