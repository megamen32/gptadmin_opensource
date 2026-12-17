package main

import (
	"crypto/rand"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/bezhook/internal/readergate"
	"github.com/megamen32/gptadmin/bezhook/publisher/lease"
)

func main() {
	port := flag.Int("port", 26472, "loopback plugin port")
	bandwidth := flag.Int("bandwidth-mb", 1, "per-proxy bandwidth limit in MiB/s (1–100)")
	stateDir := flag.String("state-dir", "", "state directory (default: STATE_DIRECTORY or user config)")
	reservedFlag := flag.String("reserved", "", "comma-separated names reserved for existing routes")
	flag.Parse()
	if *port < 1 || *port > 65535 || *bandwidth < 1 || *bandwidth > 100 {
		log.Fatal("invalid port or bandwidth")
	}
	if *stateDir == "" {
		*stateDir = strings.Split(os.Getenv("STATE_DIRECTORY"), ":")[0]
		if *stateDir == "" {
			configDir, err := os.UserConfigDir()
			if err != nil {
				log.Fatal("cannot determine state directory")
			}
			*stateDir = filepath.Join(configDir, "bezhook", "reader-gate")
		}
	}
	if err := os.MkdirAll(*stateDir, 0700); err != nil {
		log.Fatal("cannot create state directory")
	}
	lock, err := lockState(filepath.Join(*stateDir, "leases.lock"))
	if err != nil {
		log.Fatal("cannot acquire state lock")
	}
	defer lock.Close()
	statePath := filepath.Join(*stateDir, "leases.json")
	grants, err := loadState(statePath)
	if err != nil {
		log.Fatal("cannot load gate state")
	}
	reserved := map[string]bool{}
	if *reservedFlag != "" {
		for _, name := range strings.Split(*reservedFlag, ",") {
			if name == "" || name != strings.ToLower(name) || strings.TrimSpace(name) != name {
				log.Fatal("invalid reserved names")
			}
			reserved[name] = true
		}
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	handler := readergate.NewWithState(fmt.Sprintf("%dMB", *bandwidth), rand.Reader, time.Now, reserved, grants, func(next map[string]lease.Grant) error { return saveState(statePath, next) })
	s := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	log.Fatal(s.Serve(l))
}
