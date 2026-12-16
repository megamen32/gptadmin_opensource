package readergate

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	plugin "github.com/fatedier/frp/pkg/plugin/server"
)

func label(key string) (string, bool) {
	if len(key) != 64 || strings.ToLower(key) != key {
		return "", false
	}
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return "", false
	}
	h := sha256.Sum256(raw)
	return "u-" + hex.EncodeToString(h[:16]), true
}

func allowLogin(c plugin.LoginContent) bool {
	_, ok := label(c.Metas["reader_key"])
	return ok && c.User == "" && c.PoolCount >= 0 && c.PoolCount <= 1
}

func allowProxy(c plugin.NewProxyContent) bool {
	name, ok := label(c.User.Metas["reader_key"])
	p := c.NewProxy
	return ok && c.User.User == "" && len(c.User.RunID) == 64 &&
		p.ProxyType == "http" && p.ProxyName == "reader-"+name && p.SubDomain == name &&
		len(p.CustomDomains) == 0 && p.Group == "" && p.GroupKey == "" && p.RemotePort == 0 &&
		len(p.Locations) == 0 && p.HTTPUser == "" && p.HTTPPwd == "" && p.RouteByHTTPUser == ""
}

// New creates an isolated FRPS plugin. Randomness is supplied by the caller.
func New(bandwidth string, randomness io.Reader) http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reject := func() {
			_ = json.NewEncoder(w).Encode(plugin.Response{Reject: true, RejectReason: "reader policy rejected"})
		}
		if r.Method != "POST" {
			reject()
			return
		}
		var req struct {
			Version string          `json:"version"`
			Op      string          `json:"op"`
			Content json.RawMessage `json:"content"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		dec := json.NewDecoder(r.Body)
		if dec.Decode(&req) != nil || req.Version != "0.1.0" {
			reject()
			return
		}
		switch req.Op {
		case "Login":
			var c plugin.LoginContent
			if json.Unmarshal(req.Content, &c) != nil {
				reject()
				return
			}
			if !allowLogin(c) {
				reject()
				return
			}
			var cap [32]byte
			mu.Lock()
			_, err := io.ReadFull(randomness, cap[:])
			mu.Unlock()
			if err != nil {
				reject()
				return
			}
			c.RunID = hex.EncodeToString(cap[:])
			_ = json.NewEncoder(w).Encode(plugin.Response{Content: c})
		case "NewProxy":
			var c plugin.NewProxyContent
			if json.Unmarshal(req.Content, &c) != nil {
				reject()
				return
			}
			if !allowProxy(c) {
				reject()
				return
			}
			c.NewProxy.BandwidthLimit = bandwidth
			c.NewProxy.BandwidthLimitMode = "server"
			_ = json.NewEncoder(w).Encode(plugin.Response{Content: c})
		default:
			reject()
		}
	})
}

func Secure(bandwidth string) http.Handler { return New(bandwidth, rand.Reader) }
