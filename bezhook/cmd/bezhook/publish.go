package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/megamen32/gptadmin/bezhook/internal/bezhook"
	"github.com/megamen32/gptadmin/bezhook/internal/links"
	"github.com/megamen32/gptadmin/bezhook/internal/standalone"
	"github.com/megamen32/gptadmin/bezhook/publisher"
)

// unlimited stands for --ttl 0: the process, not the clock, ends such a link.
const unlimited = 100 * 365 * 24 * 3600

// claim registers the command's link with the same publisher that serves the
// MCP tool, so it can be listed and stopped like any other link. The command
// starts the transports itself, because it reports every gateway separately.
func claim(plan bezhook.Plan) (*standalone.Engine, string, error) {
	engine := &standalone.Engine{Catalog: links.Default(), Adapter: adapterName(plan.Providers[0]), Domain: plan.Domain, MaxTTL: unlimited,
		Destination: func(string) string { return "" },
		Open: func(context.Context, publisher.Grant, func(string)) (string, error) {
			if plan.OwnGateway() {
				return bezhook.Hostname(plan.URL), nil
			}
			return "", nil
		}}
	seconds := int64(unlimited)
	if plan.TTL > 0 {
		seconds = min(seconds, bezhook.Remaining(plan.TTL))
	}
	name := ""
	if plan.OwnGateway() {
		name = plan.Subdomain
	}
	result, status := engine.Call(map[string]any{"action": "create", "host": plan.LocalHost, "port": plan.LocalPort, "name": name, "private": false, "ttl_seconds": seconds})
	if status >= 400 {
		return nil, "", errors.New(fmt.Sprint(result["error"]))
	}
	return engine, result["id"].(string), nil
}

// publish runs the command until it is interrupted, stopped or expires, and
// returns its exit code.
func publish(plan bezhook.Plan, quiet bool) int {
	engine, id, err := claim(plan)
	if err != nil {
		fatal(err)
	}
	defer engine.Close()
	if !quiet {
		announce(plan)
	} else if plan.URL != "" && !plan.Reader {
		fmt.Println(plan.URL)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if plan.TTL > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, plan.TTL)
		defer cancel()
	}
	ctx, withdraw := context.WithCancelCause(ctx)
	defer withdraw(nil)
	if link, open := engine.Context(id); open {
		context.AfterFunc(link, func() { withdraw(errWithdrawn) })
	}
	stopNotice := context.AfterFunc(ctx, func() {
		if plan.TTL > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fmt.Println("bezhook: ttl expired, shutting down")
		}
	})
	defer stopNotice()

	p := &progress{plan: plan, quiet: quiet, printed: map[string]bool{}, moved: func(host string) { engine.Move(id, host) }}
	if err := bezhook.Run(ctx, plan, bezhook.Events{Gateway: p.gateway, Provider: p.provider, Failed: p.failed}); err != nil {
		return 1
	}
	if !quiet {
		if errors.Is(context.Cause(ctx), errWithdrawn) && ctx.Err() == context.Canceled {
			fmt.Println("bezhook: link closed by bezhook stop or an agent")
		}
		if plan.NamedReader {
			fmt.Println("bezhook: stopped")
		} else {
			fmt.Println("bezhook: stopped, subdomain released")
		}
	}
	return 0
}

var errWithdrawn = errors.New("withdrawn")

func adapterName(provider string) string {
	if provider == "frp" {
		return "bezhook"
	}
	return provider
}

func announce(plan bezhook.Plan) {
	fmt.Printf("bezhook v%v\n", version)
	if plan.URL != "" && !plan.Reader {
		fmt.Printf("  URL:      %v\n", plan.URL)
	} else if !plan.Reader {
		fmt.Printf("  URL:      (выдаст %s — случайный адрес)\n", strings.Join(plan.Providers, "+"))
	}
	fmt.Printf("  local:    %v:%v\n", plan.LocalHost, plan.LocalPort)
	if plan.OwnGateway() {
		names := make([]string, len(plan.Endpoints))
		for i, gateway := range plan.Endpoints {
			names[i] = gateway.String()
		}
		fmt.Printf("  gateways: %v\n", strings.Join(names, ", "))
	}
	fmt.Printf("  providers: %v\n", strings.Join(plan.Providers, ", "))
	switch {
	case plan.NamedReader:
		fmt.Printf("  ttl:      %v (named reader maximum 72h)\n", plan.TTL)
	case plan.TTL > 0:
		fmt.Printf("  ttl:      %v  (--ttl 0 = unlimited)\n", plan.TTL)
	default:
		fmt.Printf("  ttl:      unlimited\n")
	}
}

// progress prints each change once.
type progress struct {
	plan    bezhook.Plan
	quiet   bool
	moved   func(host string)
	mu      sync.Mutex
	printed map[string]bool
	urlOnce sync.Once
}

func (p *progress) once(key, mark, line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	full := key + "|" + mark + "|" + line
	if p.quiet || p.printed[full] {
		return
	}
	p.printed[full] = true
	fmt.Printf("  [%v] %v\n", mark, line)
}

func (p *progress) gateway(st bezhook.GatewayState) {
	if st.Phase == "login rejected" {
		fmt.Fprintf(os.Stderr, "  [!!] %s login rejected: token mismatch\n", st.Gateway.String())
		return
	}
	if p.plan.Reader && st.Online {
		p.urlOnce.Do(func() {
			if p.quiet {
				fmt.Println(p.plan.URL)
			} else {
				fmt.Printf("  URL:      %s\n", p.plan.URL)
			}
		})
	}
	mark, line := "!!", st.Phase
	if st.Err != "" && !p.plan.Reader {
		line += ": " + st.Err
	}
	if st.Online {
		mark, line = "ok", st.Gateway.String()+" online"
	} else if st.Phase == "stopped" {
		line = st.Gateway.String() + " stopped"
	}
	p.once(st.Gateway.String(), mark, line)
}

func (p *progress) provider(st bezhook.ProviderState) {
	mark, line := "!!", st.Name+" "+st.Err
	if st.Online {
		mark, line = "ok", st.Name+" "+st.URL
		if !p.plan.OwnGateway() {
			p.moved(bezhook.Hostname(st.URL))
			if p.quiet {
				p.urlOnce.Do(func() { fmt.Println(st.URL) })
			}
		}
	}
	p.once(st.Name, mark, line)
}

func (p *progress) failed(provider string, err error) {
	switch {
	case provider != "frp":
		fmt.Fprintln(os.Stderr, "bezhook: "+provider+": "+err.Error())
	case p.plan.NamedReader && err.Error() == "reader name rejected":
		fmt.Fprintln(os.Stderr, "bezhook: reader tunnel failed: name unavailable or not permitted")
	case p.plan.Reader:
		fmt.Fprintln(os.Stderr, "bezhook: reader tunnel failed")
	default:
		fmt.Fprintln(os.Stderr, "bezhook: frp: "+err.Error())
	}
}
