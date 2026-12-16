package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/readergate"
)

func main() {
	port := flag.Int("port", 26472, "loopback plugin port")
	bandwidth := flag.Int("bandwidth-mb", 1, "per-proxy bandwidth limit in MiB/s (1–100)")
	flag.Parse()
	if *port < 1 || *port > 65535 || *bandwidth < 1 || *bandwidth > 100 {
		log.Fatal("invalid port or bandwidth")
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	s := &http.Server{Handler: readergate.Secure(fmt.Sprintf("%dMB", *bandwidth)), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	log.Fatal(s.Serve(l))
}
