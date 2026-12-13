// Isolated HTTP handoff experiment. The supervisor retains the inherited listener.
package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type gate struct {
	sync.RWMutex
	next    http.Handler
	pending atomic.Int64
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mcp := r.Method == http.MethodPost && r.URL.Path == "/mcp"
	if mcp {
		g.pending.Add(1)
	}
	g.RLock()
	defer g.RUnlock()
	if mcp {
		g.pending.Add(-1)
	}
	if r.Context().Err() == nil {
		g.next.ServeHTTP(w, r)
	}
}

func destination(args []string) (string, error) {
	if len(args) == 0 {
		return "http://192.0.2.2:4300", nil
	}
	if len(args) == 1 && args[0] == "staged" {
		return "http://192.0.2.3:4447", nil
	}
	return "", fmt.Errorf("unknown fixture ingress")
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("missing listener descriptor")
	}
	target, err := destination(os.Args[2:])
	if err != nil {
		log.Fatal(err)
	}
	fd, err := strconv.Atoi(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "ingress")
	l, err := net.FileListener(f)
	if err != nil {
		log.Fatal(err)
	}
	f.Close()
	u, _ := url.Parse(target)
	p := httputil.NewSingleHostReverseProxy(u)
	p.Transport = &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: 30 * time.Second}
	g := &gate{next: p}
	g.Lock()
	s := http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 180 * time.Second}
	go func() { log.Fatal(s.Serve(l)) }()
	fmt.Println("closed")
	closed := true
	for {
		var cmd string
		if _, err := fmt.Scanln(&cmd); err != nil {
			return
		}
		switch {
		case cmd == "pending" && closed:
			fmt.Println(g.pending.Load())
			continue
		case cmd == "close" && !closed:
			g.Lock()
		case cmd == "open" && closed:
			g.Unlock()
		default:
			log.Fatal("bad transition")
		}
		closed = !closed
		fmt.Println(cmd)
	}
}
