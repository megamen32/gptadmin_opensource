// Package edge carries one local port through an external tunnel provider. The
// Server uses it when a machine prefers another provider to the built-in
// gateway; visitors, expiry and revocation stay with the publisher package.
package edge

import (
	"context"
	"errors"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/bezhook"
)

// Adapters are the providers that can replace the built-in gateway.
var Adapters = []string{"cloudflared", "ngrok"}

const openLimit = 45 * time.Second

// Installed returns an installation hint when the provider is missing here.
func Installed(adapter string) (hint string, ok bool) {
	bin, hint := bezhook.FindBin(adapter, bezhook.ExtraBinDirs())
	return hint, bin != ""
}

// Open tunnels a loopback port and returns the assigned hostname once it is
// known. The tunnel closes with ctx. moved reports a new hostname after the
// provider restarted, because free tunnels do not keep their address.
func Open(ctx context.Context, adapter string, port int, moved func(host string)) (string, error) {
	hint, ok := Installed(adapter)
	if !ok {
		return "", errors.New(hint)
	}
	hosts, trouble, exited := make(chan string), make(chan string, 1), make(chan string, 1)
	run := bezhook.RunCloudflared
	if adapter == "ngrok" {
		run = bezhook.RunNgrok
	}
	report := func(st bezhook.ProviderState) {
		if !st.Online {
			ended := trouble
			if st.Exited {
				ended = exited
			}
			select {
			case ended <- st.Err:
			default:
			}
			return
		}
		select {
		case hosts <- bezhook.Hostname(st.URL):
		case <-ctx.Done():
		}
	}
	go func() { _ = run(ctx, bezhook.Options{LocalHost: "127.0.0.1", LocalPort: port}, report) }()
	limit := time.NewTimer(openLimit)
	defer limit.Stop()
	select {
	case host := <-hosts:
		go follow(ctx, host, hosts, moved)
		return host, nil
	case <-ctx.Done():
		return "", errors.New(adapter + " was stopped before it was ready")
	case reason := <-exited:
		return "", errors.New(adapter + ": " + reason)
	case <-limit.C:
		select {
		case reason := <-trouble:
			return "", errors.New(adapter + ": " + reason)
		default:
			return "", errors.New(adapter + " assigned no address in time")
		}
	}
}

func follow(ctx context.Context, current string, hosts <-chan string, moved func(string)) {
	for {
		select {
		case host := <-hosts:
			if host != current {
				current = host
				moved(host)
			}
		case <-ctx.Done():
			return
		}
	}
}
