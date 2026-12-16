package readergate

import (
	"strings"
	"testing"

	plugin "github.com/fatedier/frp/pkg/plugin/server"
)

func TestReaderPolicy(t *testing.T) {
	key := strings.Repeat("01", 32)
	name, _ := label(key)
	for _, tc := range []struct {
		pool int
		want bool
	}{{-1, false}, {0, true}, {1, true}, {2, false}} {
		var login plugin.LoginContent
		login.Metas = map[string]string{"reader_key": key}
		login.PoolCount = tc.pool
		if allowLogin(login) != tc.want {
			t.Errorf("unexpected decision for pool %d", tc.pool)
		}
	}
	for _, tc := range []struct {
		host string
		kind string
		want bool
	}{{name, "http", true}, {"other", "http", false}, {name, "tcp", false}} {
		var proxy plugin.NewProxyContent
		proxy.User.Metas = map[string]string{"reader_key": key}
		proxy.User.RunID = strings.Repeat("0", 64)
		proxy.NewProxy.ProxyName = "reader-" + name
		proxy.NewProxy.SubDomain = tc.host
		proxy.NewProxy.ProxyType = tc.kind
		if allowProxy(proxy) != tc.want {
			t.Errorf("unexpected decision for %s, matching host: %t", tc.kind, tc.host == name)
		}
	}
}
