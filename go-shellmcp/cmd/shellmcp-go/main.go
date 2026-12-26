package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/server"
)

func main() {
	// A question about the version must never start a second executor.
	if server.VersionRequested(os.Args[1:]) {
		fmt.Println(server.VersionLine("shellmcp-go"))
		return
	}
	// Offline owner decisions must never start the executor.
	if len(os.Args) > 1 && os.Args[1] == "sign-roster" {
		if err := signRoster(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "issue-v06-rights" || os.Args[1] == "revoke-v06-rights") {
		if err := signV06Rights(os.Args[1], os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "install-v06-rights" {
		if err := installV06Rights(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if handled, err := server.DetachedWorkerCLI(ctx, os.Args[1:]); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg := server.FromEnv()
	cfg.CallJournal = cfg.CallJournal.WithDefaultDir(cfg.IdentityDir)
	if err := cfg.Validate(); err != nil {
		log.Fatal(err)
	}
	cfg.ConnectionRightsKey = strings.TrimSpace(os.Getenv("SHELLMCP_CONNECTION_RIGHTS_KEY"))
	srv := server.New(cfg)
	defer srv.Close()
	if executable, err := os.Executable(); err == nil {
		srv.SetDetachedWorkerExecutable(executable)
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
