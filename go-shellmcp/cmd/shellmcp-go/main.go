package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if handled, err := server.DetachedWorkerCLI(ctx, os.Args[1:]); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg := server.FromEnv()
	if err := cfg.Validate(); err != nil {
		log.Fatal(err)
	}
	srv := server.New(cfg)
	defer srv.Close()
	if os.Getenv("SHELLMCP_DURABLE_LINUX_WORKER") == "1" {
		if executable, err := os.Executable(); err == nil {
			srv.SetDetachedWorkerExecutable(executable)
		}
	}
	if server.MCPTransportRequested(os.Args[1:], os.Getenv("SHELLMCP_TRANSPORT")) {
		if err := srv.ServeMCPStdio(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
			log.Fatal(err)
		}
		return
	}
	if err := srv.ListenAndServeContext(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
