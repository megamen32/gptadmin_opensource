package publisher

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/bezhook/publisher/lifecycle"
)

const AuthPath = "/admin/expose-auth"
const LoginPath = "/_gptadmin/expose-login"
const SessionCookieName = "__Host-gptadmin-exposure"

// Runtime holds only per-process stream and one-time-code state.
type Runtime struct {
	runs  sync.Map
	codes sync.Map
}

// IngressAdapters supplies state, policy and the authenticated member transport.
type IngressAdapters struct {
	RestoreDomain   func()
	BaseDomain      func() string
	Scheme          func() string
	Origin          func() string
	Now             func() time.Time
	Nonce           func() string
	View            func() (State, error)
	Live            func(string, time.Time) bool
	IsAdmin         func(*http.Request) bool
	IsSecure        func(*http.Request) bool
	AdminCookieName string
	IsLocal         func(string) bool
	RemoteDial      func(context.Context, context.Context, string, string) (net.Conn, error)
}

func HostID(host, base string) (string, string, bool) {
	if base == "" {
		return "", "", false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	label, ok := strings.CutSuffix(host, "."+base)
	if !ok || label == "" || strings.Contains(label, ".") {
		return "", "", false
	}
	id, ok := lifecycle.ServerLabelID(label)
	if !ok {
		return "", "", false
	}
	return id, label, true
}

func mac(state State, purpose, payload string) string {
	h := hmac.New(sha256.New, state.Key)
	_, _ = h.Write([]byte(purpose + ":" + payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func cookieValue(state State, g Grant) string {
	payload := g.ID + "." + strconv.FormatInt(g.Expires, 10)
	return payload + "." + mac(state, "cookie", payload)
}

func viewerAllowed(r *http.Request, state State, g Grant) bool {
	if !g.Private {
		return true
	}
	cookie, err := r.Cookie(SessionCookieName)
	return err == nil && hmac.Equal([]byte(cookie.Value), []byte(cookieValue(state, g)))
}

func safeNext(v string) string {
	if v == "" || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.ContainsAny(v, "\r\n\\") {
		return "/"
	}
	return v
}

// StripCredentials keeps application cookies and removes both Hub credentials.
func StripCredentials(req *http.Request, adminCookie string) {
	cookies := req.Cookies()
	req.Header.Del("Cookie")
	for _, c := range cookies {
		if c.Name != adminCookie && c.Name != SessionCookieName {
			req.AddCookie(c)
		}
	}
}

func (rt *Runtime) Ingress(next http.Handler, a IngressAdapters) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.RestoreDomain()
		if id, label, ok := HostID(r.Host, a.BaseDomain()); ok {
			rt.serve(w, r, id, label, a)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// GrantHandler serves exactly one link whose hostname belongs to another
// provider. The caller mounts it where only that provider's tunnel arrives, so
// sign-in, expiry and revocation are the same as on the own gateway.
func (rt *Runtime) GrantHandler(g Grant, a IngressAdapters) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { rt.serve(w, r, g.ID, g.Label(), a) })
}

func (rt *Runtime) serve(w http.ResponseWriter, r *http.Request, id, label string, a IngressAdapters) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	state, err := a.View()
	if err != nil {
		http.Error(w, "exposure storage unavailable", http.StatusServiceUnavailable)
		return
	}
	g, ok := state.Grants[id]
	if !ok || g.Revoked || g.Label() != label {
		http.NotFound(w, r)
		return
	}
	if g.Expires <= a.Now().Unix() {
		rt.Stop(id)
		http.Error(w, "this exposure has expired", http.StatusGone)
		return
	}
	if r.URL.Path == LoginPath {
		rt.login(w, r, state, g, a)
		return
	}
	if !viewerAllowed(r, state, g) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			hub := strings.TrimRight(a.Origin(), "/")
			if hub == "" {
				http.Error(w, "hub public origin is not configured", http.StatusServiceUnavailable)
				return
			}
			http.Redirect(w, r, hub+AuthPath+"?id="+url.QueryEscape(id)+"&next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		http.Error(w, "login required", http.StatusUnauthorized)
		return
	}
	run := rt.runFor(g, a)
	StripCredentials(r, a.AdminCookieName)
	proxy := &httputil.ReverseProxy{
		Transport: run.transport, FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = net.JoinHostPort(g.Host, strconv.Itoa(g.Port))
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			if a.IsSecure(pr.In) || a.Scheme() == "https" {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			hint := "nothing is listening there, or the host is offline"
			if errors.Is(err, context.Canceled) {
				hint = "request canceled"
			}
			http.Error(w, "the exposed service is unreachable: "+hint, http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func (rt *Runtime) login(w http.ResponseWriter, r *http.Request, state State, g Grant, a IngressAdapters) {
	code := r.URL.Query().Get("code")
	parts := strings.Split(code, ".")
	if len(parts) != 4 || parts[0] != g.ID {
		http.Error(w, "invalid login code", http.StatusForbidden)
		return
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	payload := strings.Join(parts[:3], ".")
	if err != nil || exp < a.Now().Unix() || !hmac.Equal([]byte(parts[3]), []byte(mac(state, "code", payload))) {
		http.Error(w, "invalid or expired login code", http.StatusForbidden)
		return
	}
	if _, used := rt.codes.LoadOrStore(code, exp); used {
		http.Error(w, "login code already used", http.StatusForbidden)
		return
	}
	rt.codes.Range(func(k, v any) bool {
		if v.(int64) < a.Now().Unix() {
			rt.codes.Delete(k)
		}
		return true
	})
	http.SetCookie(w, &http.Cookie{Name: SessionCookieName, Value: cookieValue(state, g), Path: "/", Expires: time.Unix(g.Expires, 0), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusFound)
}

func (rt *Runtime) AuthHTTP(w http.ResponseWriter, r *http.Request, a IngressAdapters) {
	if !a.IsAdmin(r) {
		http.Redirect(w, r, "/admin/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	state, err := a.View()
	g, ok := state.Grants[r.URL.Query().Get("id")]
	if err != nil || !ok || !Live(g, a.Now().Unix()) || !g.Private {
		http.NotFound(w, r)
		return
	}
	payload := g.ID + "." + strconv.FormatInt(a.Now().Add(60*time.Second).Unix(), 10) + "." + a.Nonce()
	code := payload + "." + mac(state, "code", payload)
	dest := g.Origin(a.Scheme(), a.BaseDomain()) + LoginPath + "?code=" + url.QueryEscape(code) + "&next=" + url.QueryEscape(safeNext(r.URL.Query().Get("next")))
	http.Redirect(w, r, dest, http.StatusFound)
}

type run struct {
	ctx       context.Context
	cancel    context.CancelFunc
	transport *http.Transport
}

// Stop terminates idle and active connections belonging to one grant.
func (rt *Runtime) Stop(id string) {
	if v, ok := rt.runs.LoadAndDelete(id); ok {
		r := v.(*run)
		r.cancel()
		r.transport.CloseIdleConnections()
	}
}

type lifetimeConn struct {
	net.Conn
	stop func() bool
}

func (c *lifetimeConn) Close() error { c.stop(); return c.Conn.Close() }

func (rt *Runtime) runFor(g Grant, a IngressAdapters) *run {
	if v, ok := rt.runs.Load(g.ID); ok {
		return v.(*run)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(g.Expires, 0))
	r := &run{ctx: ctx, cancel: cancel}
	addr := net.JoinHostPort(g.Host, strconv.Itoa(g.Port))
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	r.transport = &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 4, MaxConnsPerHost: 16, IdleConnTimeout: 20 * time.Second,
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			if !a.Live(g.ID, a.Now()) {
				return nil, errors.New("exposure revoked, expired or unavailable")
			}
			dialCtx, cancelDial := context.WithCancel(dctx)
			stopDial := context.AfterFunc(ctx, cancelDial)
			defer func() { stopDial(); cancelDial() }()
			var conn net.Conn
			var err error
			if a.IsLocal(g.Target) {
				conn, err = dialer.DialContext(dialCtx, "tcp", addr)
			} else {
				conn, err = a.RemoteDial(dialCtx, ctx, g.Target, addr)
			}
			if err != nil {
				return nil, err
			}
			return &lifetimeConn{Conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}, nil
		}}
	actual, loaded := rt.runs.LoadOrStore(g.ID, r)
	if loaded {
		cancel()
		return actual.(*run)
	}
	context.AfterFunc(ctx, func() {
		rt.runs.CompareAndDelete(g.ID, r)
		r.transport.CloseIdleConnections()
	})
	return r
}
