package main

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	frplog "github.com/fatedier/frp/pkg/util/log"
	goliblog "github.com/fatedier/golib/log"
	"github.com/megamen32/gptadmin/bezhook/internal/bezhook"
	"github.com/megamen32/gptadmin/bezhook/internal/links"
	"github.com/megamen32/gptadmin/bezhook/internal/mcpstdio"
	"github.com/megamen32/gptadmin/bezhook/internal/standalone"
	"github.com/megamen32/gptadmin/bezhook/publisher"
)

var subcommands = map[string]func([]string) int{"mcp": runMCP, "list": runList, "stop": runStop}

func findBin(name string) (string, string) { return bezhook.FindBin(name, bezhook.ExtraBinDirs()) }

// quietFRP drops the frp library's own log; stdout belongs to bezhook alone.
func quietFRP() {
	frplog.Logger = frplog.Logger.WithOptions(goliblog.WithOutput(io.Discard))
}

func complain(text string) int {
	fmt.Fprintln(os.Stderr, "bezhook: "+text)
	return 1
}

// runMCP serves expose_service on stdio. Its links end with the process.
func runMCP(args []string) int {
	if len(args) != 0 {
		return complain("mcp takes no arguments; settings come from ~/.bezhook.toml and BEZHOOK_* variables")
	}
	quietFRP()
	fc, env, err := bezhook.Settings("", os.Environ())
	if err != nil {
		return complain(err.Error())
	}
	backends, err := bezhook.ParseProviders(bezhook.Backend("", fc, env))
	if err != nil {
		return complain(err.Error())
	}
	var running sync.WaitGroup
	engine := &standalone.Engine{Catalog: links.Default(), Adapter: adapterName(backends[0]), Domain: bezhook.DefaultDomain}
	engine.Open = standalone.OpenPlan(func(g publisher.Grant) (bezhook.Plan, error) {
		ttl := time.Unix(g.Expires, 0).Sub(time.Unix(g.Created, 0))
		return bezhook.Resolve(bezhook.Request{Port: g.Port, Host: g.Host, Sub: g.Name, SubSet: g.Name != "", TTL: ttl.String(), ReaderPort: readerPort}, fc, env, findBin, bezhook.ReaderIdentity)
	}, &running)
	err = mcpstdio.Serve(os.Stdin, os.Stdout, mcpstdio.Tool{Name: "bezhook", Version: version, Definition: publisher.StandaloneToolDefinition(), Call: engine.Call})
	engine.Close()
	released := make(chan struct{})
	go func() { running.Wait(); close(released) }()
	select {
	case <-released:
	case <-time.After(10 * time.Second):
	}
	if err != nil {
		return complain(err.Error())
	}
	return 0
}

func runList(args []string) int {
	if len(args) != 0 {
		return complain("list takes no arguments")
	}
	engine := standalone.Engine{Catalog: links.Default(), Domain: bezhook.DefaultDomain}
	result, _ := engine.Call(map[string]any{"action": "list"})
	rows, _ := result["exposures"].([]map[string]any)
	if len(rows) == 0 {
		fmt.Println("no open links")
		return 0
	}
	for _, row := range rows {
		until := "until " + row["expires_at"].(time.Time).Local().Format("2006-01-02 15:04")
		if row["expires_at"].(time.Time).After(time.Now().AddDate(10, 0, 0)) {
			until = "until stopped"
		}
		url := row["url"]
		if url == nil {
			url = "(opening)"
		}
		fmt.Printf("%v  %v -> %v:%v  %s  via %v\n", row["id"], url, row["host"], row["port"], until, row["adapter"])
	}
	return 0
}

func runStop(args []string) int {
	if len(args) != 1 {
		return complain("usage: bezhook stop <id>; bezhook list shows the ids")
	}
	engine := standalone.Engine{Catalog: links.Default(), Domain: bezhook.DefaultDomain}
	if result, status := engine.Call(map[string]any{"action": "revoke", "id": args[0]}); status >= 400 {
		return complain(fmt.Sprint(result["error"]))
	}
	fmt.Println("stopped " + args[0])
	return 0
}
