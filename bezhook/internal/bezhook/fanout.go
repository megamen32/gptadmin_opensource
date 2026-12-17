package bezhook

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/fatedier/frp/client"
	"github.com/fatedier/frp/client/proxy"
	"github.com/fatedier/frp/pkg/config/source"
	v1 "github.com/fatedier/frp/pkg/config/v1"
)

// ProxyName is the frp proxy name used on every gateway for this tunnel.
func ProxyName(sub string) string { return "bezhook-" + sub }

// BuildClientConfig constructs the frp client configuration for one gateway.
// It mirrors the exact shape of the generated /etc/gptadmin/frpc*.toml files:
// token auth, forced TLS with the fleet SNI, and an http-vhost proxy bound to
// the local port.
func BuildClientConfig(gw Gateway, opts Options) *v1.ClientConfig {
	loginFailExit := opts.ReaderKey == ""
	tlsEnable := true
	proxyCfg := &v1.HTTPProxyConfig{
		DomainConfig: v1.DomainConfig{
			SubDomain: opts.Subdomain,
		},
	}
	proxyCfg.Name = ProxyName(opts.Subdomain)
	if opts.ReaderKey != "" {
		proxyCfg.Name = "reader-" + opts.Subdomain
	}
	proxyCfg.Type = "http"
	proxyCfg.Transport.UseEncryption = true
	proxyCfg.Transport.UseCompression = true
	proxyCfg.LocalIP = opts.LocalHost
	proxyCfg.LocalPort = opts.LocalPort
	if opts.ManagedReader {
		proxyCfg.Plugin.Type = "bezhands-managed-reader"
	}

	cfg := &v1.ClientConfig{
		ClientCommonConfig: v1.ClientCommonConfig{
			Auth: v1.AuthClientConfig{
				Method: "token",
				Token:  opts.Token,
			},
			ServerAddr:    gw.Addr,
			ServerPort:    gw.Port,
			LoginFailExit: &loginFailExit,
			Log:           v1.LogConfig{Level: "warn"},
			Transport: v1.ClientTransportConfig{
				TLS: v1.TLSClientConfig{
					Enable:    &tlsEnable,
					TLSConfig: v1.TLSConfig{ServerName: opts.TLSServerName},
				},
			},
		},
		Proxies: []v1.TypedProxyConfig{
			{Type: "http", ProxyConfigurer: proxyCfg},
		},
	}
	if opts.ReaderKey != "" {
		cfg.Metadatas = map[string]string{"reader_key": opts.ReaderKey}
		if opts.NamedReader {
			cfg.Metadatas["reader_name"] = opts.Subdomain
			cfg.Metadatas["reader_ttl"] = opts.TTL.String()
		}
		cfg.Transport.Protocol = "wss"
		noMux := false
		cfg.Transport.TCPMux = &noMux
	}
	return cfg
}

// GatewayState is reported to the Status callback on every change.
type GatewayState struct {
	Gateway Gateway
	Online  bool
	Phase   string // frp proxy phase: "running", "start error", ...
	Err     string
}

// RunFanout connects to every gateway simultaneously and keeps each edge
// alive until ctx is done. It blocks until all gateway loops have stopped.
// Status changes are reported through cb (may be called from goroutines).
func RunFanout(ctx context.Context, opts Options, cb func(GatewayState)) error {
	if err := ValidateSubdomain(opts.Subdomain); err != nil {
		return err
	}
	if len(opts.Endpoints) == 0 {
		return fmt.Errorf("no gateways configured")
	}
	if opts.NamedReader && (opts.ReaderKey == "" || opts.ManagedReader || opts.TTL <= 0 || opts.TTL > 72*time.Hour) {
		return fmt.Errorf("invalid named reader settings")
	}
	if opts.ManagedReader && (opts.ReaderKey == "" || opts.LocalHost != "" || opts.LocalPort != 0) {
		return fmt.Errorf("managed Reader requires an identity and no local socket")
	}
	if !opts.ManagedReader && (opts.LocalPort < 1 || opts.LocalPort > 65535) {
		return fmt.Errorf("bad local port %d", opts.LocalPort)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	observed := make([]string, len(opts.Endpoints))
	rejected := false
	nameRejected := false
	for i, gw := range opts.Endpoints {
		i := i
		gw := gw
		wg.Add(1)
		go func() {
			defer wg.Done()
			runGatewayLoop(ctx, gw, opts, func(st GatewayState) {
				cb(st)
				mu.Lock()
				defer mu.Unlock()
				if opts.NamedReader && st.Phase == proxy.ProxyPhaseStartErr {
					nameRejected = true
					cancel()
					return
				}
				if st.Online {
					observed[i] = "online"
				} else if st.Phase == "login rejected" {
					observed[i] = "rejected"
				} else if st.Phase == "service exited" || st.Phase == "init error" {
					observed[i] = "unavailable"
				}
				if fanoutRejected(observed) {
					rejected = true
					cancel()
				}
			})
		}()
	}
	wg.Wait()
	if nameRejected {
		return fmt.Errorf("reader name rejected")
	}
	if rejected {
		return fmt.Errorf("gateway login rejected: token mismatch")
	}
	return nil
}

func fanoutRejected(states []string) bool {
	rejected := false
	for _, state := range states {
		if state == "" || state == "online" {
			return false
		}
		rejected = rejected || state == "rejected"
	}
	return rejected
}

func loginRejected(err error) bool {
	return err != nil && err.Error() == "login to the server failed: token in login doesn't match token from configuration. With loginFailExit enabled, no additional retries will be attempted"
}

// runGatewayLoop runs one frp client Service against one gateway and watches
// its proxy phase. Initial transient failures are retried by the outer loop;
// after login, client.Service handles reconnects internally.
func runGatewayLoop(ctx context.Context, gw Gateway, opts Options, cb func(GatewayState)) {
	name := ProxyName(opts.Subdomain)
	if opts.ReaderKey != "" {
		name = "reader-" + opts.Subdomain
	}
	for {
		cfg := BuildClientConfig(gw, opts)
		configSource := source.NewConfigSource()
		if err := configSource.ReplaceAll([]v1.ProxyConfigurer{cfg.Proxies[0].ProxyConfigurer}, nil); err != nil {
			cb(GatewayState{Gateway: gw, Online: false, Phase: "init error", Err: err.Error()})
			if !sleepCtx(ctx, 5*time.Second) {
				return
			}
			continue
		}
		serviceOpts := client.ServiceOptions{
			Common:                 &cfg.ClientCommonConfig,
			ConfigSourceAggregator: source.NewAggregator(configSource),
		}
		if opts.ReaderKey != "" {
			serviceOpts.ConnectorCreator = newReaderConnector
		}
		svc, err := client.NewService(serviceOpts)
		if err != nil {
			cb(GatewayState{Gateway: gw, Online: false, Phase: "init error", Err: err.Error()})
			if !sleepCtx(ctx, 5*time.Second) {
				return
			}
			continue
		}

		runErr := make(chan error, 1)
		go func() { runErr <- svc.Run(ctx) }()

		err, exited := watchProxyPhase(ctx, svc, name, gw, cb, runErr)

		// Wait for either Run to finish or ctx to be done.
		if !exited {
			err = <-runErr
		}
		if ctx.Err() != nil {
			cb(GatewayState{Gateway: gw, Online: false, Phase: "stopped"})
			return
		}
		if loginRejected(err) {
			cb(GatewayState{Gateway: gw, Phase: "login rejected"})
			svc.Close()
			return
		}
		cb(GatewayState{Gateway: gw, Online: false, Phase: "service exited"})
		svc.Close()
		if !sleepCtx(ctx, 5*time.Second) {
			return
		}
	}
}

// watchProxyPhase polls the proxy status until it reaches a terminal phase
// for this connection attempt, reporting transitions through cb. It returns
// once the proxy is running (traffic can flow) or ctx is done; later
// disconnects are handled by the frp reconnect loop.
func watchProxyPhase(ctx context.Context, svc *client.Service, name string, gw Gateway, cb func(GatewayState), runErr <-chan error) (error, bool) {
	exp := svc.StatusExporter()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	lastPhase := ""
	for {
		select {
		case <-ctx.Done():
			return nil, false
		case err := <-runErr:
			return err, true
		case <-tick.C:
			st, ok := exp.GetProxyStatus(name)
			phase, errMsg := "", ""
			if ok {
				phase, errMsg = st.Phase, st.Err
			}
			if phase == lastPhase {
				continue
			}
			lastPhase = phase
			switch phase {
			case proxy.ProxyPhaseRunning:
				cb(GatewayState{Gateway: gw, Online: true, Phase: phase})
				return nil, false
			case proxy.ProxyPhaseStartErr, proxy.ProxyPhaseCheckFailed:
				cb(GatewayState{Gateway: gw, Online: false, Phase: phase, Err: errMsg})
				// frp retries registration after start error; keep watching
				// so a later success (e.g. a freed subdomain) is reported.
			case proxy.ProxyPhaseClosed:
				cb(GatewayState{Gateway: gw, Online: false, Phase: phase, Err: errMsg})
			}
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
