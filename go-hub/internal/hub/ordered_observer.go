package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

type orderedConfig struct {
	quorum.Config
	StatusFile     string `json:"status_file"`
	ObserverConfig string `json:"observer_config,omitempty"`
	NodeConfig     string `json:"node_config,omitempty"`
	MeshSocket     string `json:"mesh_socket,omitempty"`
	ServiceSocket  string `json:"service_socket,omitempty"`
}

func saveMeshConfig(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeSecretFileAtomic(path, data)
}

func saveMeshNodeConfig(path, keyPath, domainPubkey, rosterFile, rosterCache, statusFile string) error {
	return saveMeshConfig(path, map[string]any{
		"key_path":             keyPath,
		"domain_pubkey":        domainPubkey,
		"roster_file":          rosterFile,
		"roster_cache":         rosterCache,
		"status_file":          statusFile,
		"use_n0_public_relays": true,
		"bind_addr":            "0.0.0.0:0",
	})
}

// Resolve siblings of the running node, including installations reached by symlink.
func meshExecutable(name string) (string, error) {
	envName := "GPTADMIN_MESH_ROSTER_BIN"
	if name == "meshd" {
		envName = "GPTADMIN_MESHD_BIN"
	}
	if name == "mesh-node" {
		envName = "GPTADMIN_MESH_NODE_BIN"
	}
	if configured := strings.TrimSpace(os.Getenv(envName)); configured != "" {
		return configured, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(exe), name)
	return exec.LookPath(path)
}

func (s *Server) bootstrapOrdered(ctx context.Context) (orderedConfig, error) {
	var cfg orderedConfig
	roster, err := meshExecutable("mesh-roster")
	if err != nil {
		return cfg, err
	}
	if _, err = meshExecutable("meshd"); err != nil {
		return cfg, err
	}
	dir := filepath.Join(s.cfg.ConfigDir, "ordered-mesh")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return cfg, err
	}
	nodeKey := filepath.Join(dir, "node.key")
	raw, err := exec.CommandContext(ctx, roster, "keygen", "--key", nodeKey).Output()
	if err != nil {
		return cfg, err
	}
	id := strings.TrimSpace(string(raw))
	members := filepath.Join(dir, "members.json")
	invitation := strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_INVITATION"))
	if invitation != "" {
		pin, readErr := os.ReadFile(filepath.Join(dir, "domain.key.pub"))
		if readErr != nil {
			return cfg, fmt.Errorf("ordered join requires an independently pinned domain.key.pub: %w", readErr)
		}
		files := rosterFiles{Pin: string(pin), Path: filepath.Join(dir, "roster.json"), Cache: filepath.Join(dir, "cache.json"), floor: filepath.Join(dir, "roster.confirmed.json")}
		if err = files.installInvitation(ctx, invitation, id); err != nil {
			return cfg, err
		}
	} else if _, err = os.Stat(filepath.Join(dir, "roster.json")); os.IsNotExist(err) {
		// A lost roster is not permission to create a one-node replacement.
		for _, name := range []string{"domain.key.pub", "domain.key", "cache.json", "roster.confirmed.json"} {
			if _, statErr := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(statErr) {
				return cfg, fmt.Errorf("ordered roster missing with existing %s; restore signed roster", name)
			}
		}
		if err = saveMeshConfig(members, []map[string]string{{"name": s.orderedNodeID(), "node_id": id}}); err != nil {
			return cfg, err
		}
		domain := strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_DOMAIN"))
		if domain == "" {
			domain = "gptadmin"
		}
		if err = exec.CommandContext(ctx, roster, "publish", dir, domain, members).Run(); err != nil {
			return cfg, err
		}
	} else if err != nil {
		return cfg, err
	}
	pin, err := os.ReadFile(filepath.Join(dir, "domain.key.pub"))
	if err != nil {
		return cfg, err
	}
	if peers := strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_PEERS_JSON")); peers != "" {
		if err := json.Unmarshal([]byte(peers), &cfg.Peers); err != nil {
			return cfg, err
		}
	}
	cfg.NodeID = id
	cfg.StatusFile = filepath.Join(dir, "owner-status.json")
	cfg.ObserverConfig = filepath.Join(dir, "meshd.toml")
	cfg.NodeConfig = filepath.Join(dir, "mesh-node.json")
	cfg.MeshSocket = filepath.Join(dir, "core.sock")
	cfg.ServiceSocket = filepath.Join(dir, "control.sock")
	meshConfig := fmt.Sprintf("socket_path = %q\nroster_file = %q\ndomain_pubkey = %q\nroster_cache = %q\nkey_path = %q\nstatus_file = %q\nuse_n0_public_relays = true\nload_interval_secs = 2\n\n[services]\ngptadmin-control = %q\n", cfg.MeshSocket, filepath.Join(dir, "roster.json"), strings.TrimSpace(string(pin)), filepath.Join(dir, "cache.json"), nodeKey, cfg.StatusFile, cfg.ServiceSocket)
	if err = os.WriteFile(cfg.ObserverConfig, []byte(meshConfig), 0600); err != nil {
		return orderedConfig{}, err
	}
	if err = saveMeshNodeConfig(cfg.NodeConfig, nodeKey, strings.TrimSpace(string(pin)), filepath.Join(dir, "roster.json"), filepath.Join(dir, "cache.json"), cfg.StatusFile); err != nil {
		return orderedConfig{}, err
	}
	if err = saveMeshConfig(s.cfg.OrderedConfigFile, cfg); err != nil {
		return orderedConfig{}, err
	}
	return cfg, nil
}

// orderedInvitation extends the signed roster through the existing membership
// join path. The invitation is public signed metadata, so it can be returned
// with the one-time join response and persisted by the installer.
func (s *Server) orderedInvitation(ctx context.Context, nodeID, name string) (string, error) {
	if nodeID == "" || name == "" {
		return "", nil
	}
	var cfg orderedConfig
	raw, err := os.ReadFile(s.cfg.OrderedConfigFile)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", err
	}
	if cfg.ObserverConfig == "" {
		return "", nil
	}
	o := s.ordered
	if o == nil || o.signedRoster == nil || o.id != cfg.NodeID {
		return "", quorum.ErrRosterLimited
	}
	current, err := o.signedRoster()
	if err != nil {
		return "", err
	}
	if current.state(cfg.NodeID, time.Now().Unix()).Limited {
		return "", quorum.ErrRosterLimited
	}
	if !current.members[nodeID] {
		current, err = o.publishRoster(ctx, current, nodeID, name)
		if err != nil {
			return "", err
		}
	}
	return string(orderedJSON(map[string]any{"domain_pubkey": strings.TrimSpace(o.rosterFiles.Pin), "envelope": json.RawMessage(current.envelope)})), nil
}

// orderedProcesses names the observers to supervise. One iroh endpoint owns
// the node key: with a mesh socket the daemon runs the succession rounds and
// serves the view over its socket, so a second endpoint started with the same
// key would only compete for the relay binding and leave one view deaf.
func orderedProcesses(cfg orderedConfig) []string {
	if cfg.MeshSocket != "" {
		if _, err := meshExecutable("meshd"); err == nil {
			return []string{"meshd"}
		}
	}
	return []string{"mesh-node"}
}

// removeStaleObserverSocket deletes the daemon socket left behind by a
// killed observer. The daemon refuses to start on an existing path ("socket
// already exists"), so after a forced stop the node would come back without
// an observer and, once the last status file ages out, follow an empty view.
// A socket that still answers belongs to a running daemon and is kept.
func removeStaleObserverSocket(path string) {
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return
	}
	conn, err := net.DialTimeout("unix", path, 250*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return
	}
	_ = os.Remove(path)
}

func (s *Server) superviseOrdered(ctx context.Context, cfg orderedConfig) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-s.taskRuntimeStop:
			cancel()
		case <-ctx.Done():
		}
	}()
	go func() {
		defer cancel()
		for ctx.Err() == nil {
			removeStaleObserverSocket(cfg.MeshSocket)
			processes := orderedProcesses(cfg)
			runCtx, stop := context.WithCancel(ctx)
			type runningProcess struct {
				cmd  *exec.Cmd
				done chan error
			}
			running := make([]runningProcess, 0, len(processes))
			for _, name := range processes {
				bin, err := meshExecutable(name)
				if err != nil {
					continue
				}
				config := cfg.ObserverConfig
				if name == "mesh-node" && cfg.NodeConfig != "" {
					config = cfg.NodeConfig
				}
				cmd := exec.CommandContext(runCtx, bin, "--config", config)
				cmd.Cancel = func() error {
					if cmd.Process == nil {
						return nil
					}
					return cmd.Process.Signal(syscall.SIGTERM)
				}
				cmd.WaitDelay = 2 * time.Second
				if err := cmd.Start(); err != nil {
					continue
				}
				done := make(chan error, 1)
				running = append(running, runningProcess{cmd: cmd, done: done})
				go func() { done <- cmd.Wait() }()
			}
			if len(running) > 0 {
				// Both v2 observers watch the signed file live. Restarting on every
				// renewal would drop the very connections needed to distribute it.
				select {
				case <-ctx.Done():
				case <-running[0].done:
					running = running[1:]
				}
			}
			stop()
			for _, process := range running {
				select {
				case <-process.done:
				case <-time.After(2 * time.Second):
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
}
