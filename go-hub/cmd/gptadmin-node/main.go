package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
	"github.com/megamen32/gptadmin/go-hub/internal/node"
	"github.com/megamen32/gptadmin/go-hub/internal/sequencecli"
	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

func main() {
	// A question about the version must never start a second node.
	if shell.VersionRequested(os.Args[1:]) {
		fmt.Printf("gptadmin-node build %s commit %s\n", hub.BuildVersion, hub.GitCommit)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "sequence-authority" {
		if err := sequencecli.Run(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "--mesh-pair" {
		if err := meshPair(ctx, os.Args[2:], os.Stdin, os.Stdout); err != nil {
			if len(os.Args) > 4 && os.Args[4] == "json" {
				printMeshStatus(os.Args[2], err)
			} else {
				log.Print(err)
			}
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--mesh-stdio" {
		args := os.Args[2:]
		if len(args) == 4 && args[0] == "--json" {
			err := meshStdio(ctx, args[1:], os.Stdin, os.Stdout)
			printMeshStatus("connect", err)
			if err != nil {
				os.Exit(1)
			}
			return
		}
		if err := meshStdio(ctx, args, os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if handled, err := shell.DetachedWorkerCLI(ctx, os.Args[1:]); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := shell.EnableNodeBudget(); err != nil {
		log.Fatalf("configure Node resource budget: %v", err)
	}
	standby := os.Getenv("GPTADMIN_NODE_STANDBY")
	if standby != "" && (standby != "1" || os.Getenv("BEZHANDS_READER_PROVISIONAL") != "" ||
		!provisionalPipes(os.Stdin, os.Stdout)) {
		log.Fatal("standby requires an exclusive local activation controller")
	}
	if mode := os.Getenv("BEZHANDS_READER_PROVISIONAL"); mode != "" {
		if mode != "1" || os.Getenv("BEZHANDS_MANAGED_READER_IDENTITY_DIR") == "" || !provisionalPipes(os.Stdin, os.Stdout) {
			log.Fatal("invalid provisional Reader configuration")
		}
		input, output := os.Stdin, os.Stdout
		os.Stdout = os.Stderr
		ignoreProvisionalSIGPIPE()
		go func() {
			var commit func() (func(), error)
			if marker := os.Getenv("BEZHANDS_READER_COMMIT_MARKER"); marker != "" {
				commit = func() (func(), error) { return commitProvisionalMarker(marker) }
			}
			if !awaitProvisional(ctx, input, output, 2*time.Minute, verifyProvisionalIssuer, commit) {
				stop()
			}
		}()
	}
	cfg := hub.FromEnv()
	if len(os.Args) > 1 && os.Args[1] == "provision-sequence" {
		if len(os.Args) != 3 {
			log.Fatal("usage: gptadmin-node provision-sequence SIGNED_MANIFEST")
		}
		if err := hub.ProvisionStoppedSequenceDomain(cfg, os.Args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	executor := shell.FromEnv()
	executor = applyExecutorDefaults(cfg, executor)
	listener, activated, err := hub.AdoptSystemdTCPListener()
	if err != nil {
		log.Fatal(err)
	}
	if !activated {
		listener, err = net.Listen("tcp", cfg.Addr)
		if err != nil {
			log.Fatal(err)
		}
	}
	if standby == "1" {
		if !standbyListenerAllowed(listener) {
			log.Fatal("standby requires a loopback listener")
		}
		cfg = preparedListenerConfig(cfg, listener)
		if err := executor.Validate(); err != nil {
			log.Fatalf("validate standby executor: %v", err)
		}
		if err := awaitStandbyActivation(ctx, os.Stdin, os.Stdout, listener.Addr().String()); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("gptadmin-node listening addr=%s", listener.Addr())
	var start func(context.Context, *shell.Server) (func(), error)
	if service := os.Getenv("GPTADMIN_DIRECT_SERVICE"); service != "" {
		start = func(ctx context.Context, live *shell.Server) (func(), error) {
			return startDirect(ctx, live, executor, cfg.ConfigDir, service, os.Getenv("GPTADMIN_MESH_CORE_SOCKET"))
		}
	}
	if err := node.RunWithDirect(ctx, listener, activated, cfg, executor, start); err != nil {
		log.Fatal(err)
	}
}

// applyExecutorDefaults preserves explicit executor settings while binding Node state to its configured root.
func applyExecutorDefaults(cfg hub.Config, executor shell.Config) shell.Config {
	// Unified-node defaults keep all state under the configured node root.
	// Explicit legacy paths remain usable during migration.
	if os.Getenv("SHELL_IDENTITY_DIR") == "" && os.Getenv("SHELLMCP_IDENTITY_DIR") == "" {
		executor.IdentityDir = cfg.ConfigDir
	}
	if os.Getenv("SHELL_SPOOL_DIR") == "" && os.Getenv("SHELLMCP_SPOOL_DIR") == "" && os.Getenv("SHELL_SPILL_DIR") == "" && os.Getenv("SHELLMCP_SPILL_DIR") == "" {
		executor.SpillDir = filepath.Join(cfg.ConfigDir, "spool")
		if os.Getenv("SHELL_OUTBOX_DIR") == "" && os.Getenv("SHELLMCP_OUTBOX_DIR") == "" {
			executor.OutboxDir = filepath.Join(executor.SpillDir, "outbox")
		}
	}
	// The embedded supervisor's durable child registry lives alongside the
	// node identity unless an operator selected a different registry explicitly.
	if executor.MCPConfig == "" {
		executor.MCPConfig = filepath.Join(cfg.ConfigDir, "shellmcp-mcp.json")
	}
	executor.CallJournal = executor.CallJournal.WithDefaultDir(executor.IdentityDir)
	return executor
}

// A prepared process binds port zero, but owner WebSocket frames execute via
// the Hub's concrete loopback address. Keep the two paths on the same socket.
func preparedListenerConfig(cfg hub.Config, listener net.Listener) hub.Config {
	cfg.Addr = listener.Addr().String()
	return cfg
}
