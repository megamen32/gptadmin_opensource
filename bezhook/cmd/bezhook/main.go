// bezhook: one-command public tunnel for a local port.
//
//	bezhook 3000                 -> https://your-subdomain.t.gptadmin.example
//	bezhook 3000 --sub myapp     -> https://myapp.t.became.bezrabotnyi.com
//
// Connects to every fleet gateway (node-100, relay02, relay01) at once, so the
// tunnel keeps working while any single gateway is alive. Default lease TTL
// is 72h of process lifetime; --ttl 0 disables the limit.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"

	"github.com/megamen32/gptadmin/bezhook/internal/bezhook"
)

var version = "0.4.0"

// Set at build time only for the isolated reader fixture.
var readerPort = "443"

func usage(fs *flag.FlagSet) {
	fmt.Fprintf(os.Stderr, "bezhook v%s — expose a local port over HTTPS\n\n", version)
	fmt.Fprintf(os.Stderr, "Usage: bezhook [flags] <local-port>\n")
	fmt.Fprintf(os.Stderr, "       bezhook mcp         MCP server with the expose_service tool (stdio)\n")
	fmt.Fprintf(os.Stderr, "       bezhook list        links open on this computer\n")
	fmt.Fprintf(os.Stderr, "       bezhook stop <id>   close one of them\n\n")
	fmt.Fprintln(os.Stderr, "Fresh reader: assigned name at https://<name>.t.became.bezrabotnyi.com; default TTL 72h.")
	fmt.Fprintln(os.Stderr, "A named reader requests an available, permitted name for a positive TTL up to 72h.")
	fmt.Fprintln(os.Stderr, "Configured fleet settings select the fleet instead.")
	fmt.Fprintln(os.Stderr)
	fs.PrintDefaults()
	fmt.Fprintf(os.Stderr, "\nExamples:\n")
	fmt.Fprintf(os.Stderr, "  bezhook 3000                 assigned reader name\n")
	fmt.Fprintf(os.Stderr, "  bezhook 3000 --sub myapp     request a named reader\n")
	fmt.Fprintf(os.Stderr, "  bezhook 8080 --endpoints relay02.bezrabotnyi.com:27000\n")
}

func main() {
	fs := flag.NewFlagSet("bezhook", flag.ExitOnError)
	fs.Usage = func() { usage(fs) }
	var (
		port      = fs.Int("port", 0, "local port to expose (or give it positionally)")
		sub       = fs.String("sub", "", "request a subdomain (default: assigned name)")
		host      = fs.String("host", "127.0.0.1", "local host to forward to")
		ttl       = fs.String("ttl", "", "max lifetime, e.g. 72h/30m (default 72h); 0 unlimited except named reader")
		backend   = fs.String("backend", "", "primary tunnel provider: frp | cloudflared | ngrok (default frp, overrides config/env)")
		also      = fs.String("also", "", "extra providers to run simultaneously, e.g. cloudflared,ngrok")
		endpoints = fs.String("endpoints", "", "comma-separated host:port gateway list (overrides config/env)")
		token     = fs.String("token", "", "fleet auth token (overrides config/env)")
		domain    = fs.String("domain", "", "public domain suffix (overrides config/env)")
		config    = fs.String("config", "", fmt.Sprintf("config file (default %s, optional)", bezhook.DefaultConfigPath()))
		quiet     = fs.Bool("quiet", false, "print only the public URL")
		showVer   = fs.Bool("version", false, "print version and exit")
	)
	if len(os.Args) > 1 {
		if run, ok := subcommands[os.Args[1]]; ok {
			os.Exit(run(os.Args[2:]))
		}
	}
	_ = fs.Parse(reorderLeadingPort(os.Args[1:]))
	subSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "sub" {
			subSet = true
		}
	})

	if *showVer {
		fmt.Println("bezhook v" + version)
		return
	}

	quietFRP()

	if *port == 0 && fs.NArg() > 0 {
		fmt.Sscanf(fs.Arg(0), "%d", port)
	}
	if *port == 0 {
		usage(fs)
		os.Exit(2)
	}

	fc, env, err := bezhook.Settings(*config, os.Environ())
	if err != nil {
		fatal(err)
	}
	plan, err := bezhook.Resolve(bezhook.Request{Port: *port, Host: *host, Sub: *sub, SubSet: subSet, TTL: *ttl, Backend: *backend, Also: *also,
		Token: *token, Domain: *domain, Endpoints: *endpoints, ReaderPort: readerPort}, fc, env, findBin, bezhook.ReaderIdentity)
	for _, note := range plan.Notes {
		fmt.Fprintln(os.Stderr, "bezhook: "+note)
	}
	if errors.Is(err, bezhook.ErrNoProvider) {
		os.Exit(1)
	}
	if err != nil {
		fatal(err)
	}
	os.Exit(publish(plan, *quiet))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "bezhook: error: "+err.Error())
	os.Exit(1)
}

// reorderLeadingPort moves a leading pure-numeric argument ("bezhook 3000
// --sub x") to the end so the stdlib flag package still sees the flags;
// flag parsing stops at the first positional otherwise.
func reorderLeadingPort(args []string) []string {
	if len(args) == 0 {
		return args
	}
	if n, err := strconv.Atoi(args[0]); err == nil && n > 0 && n <= 65535 {
		out := make([]string, 0, len(args))
		out = append(out, args[1:]...)
		out = append(out, args[0])
		return out
	}
	return args
}
