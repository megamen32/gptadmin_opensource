package hub

import (
	"context"
	"encoding/json"
	"fmt"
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
		input, readErr := os.ReadFile(invitation)
		if readErr != nil {
			return cfg, readErr
		}
		cmd := exec.CommandContext(ctx, roster, "join", dir)
		cmd.Stdin = strings.NewReader(string(input))
		if err = cmd.Run(); err != nil {
			return cfg, err
		}
	} else {
		if err = saveMeshConfig(members, []map[string]string{{"name": s.orderedNodeID(), "node_id": id}}); err != nil {
			return cfg, err
		}
		if _, err = os.Stat(filepath.Join(dir, "roster.json")); os.IsNotExist(err) {
			if err = exec.CommandContext(ctx, roster, "publish", dir, func() string {
				if v := strings.TrimSpace(os.Getenv("GPTADMIN_ORDERED_DOMAIN")); v != "" {
					return v
				}
				return "gptadmin"
			}(), members).Run(); err != nil {
				return cfg, err
			}
		}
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
	cfg.MeshSocket = filepath.Join(dir, "core.sock")
	cfg.ServiceSocket = filepath.Join(dir, "control.sock")
	meshConfig := fmt.Sprintf("socket_path = %q\nroster_file = %q\ndomain_pubkey = %q\nroster_cache = %q\nkey_path = %q\nuse_n0_public_relays = true\nload_interval_secs = 2\n\n[services]\ngptadmin-control = %q\n", cfg.MeshSocket, filepath.Join(dir, "roster.json"), strings.TrimSpace(string(pin)), filepath.Join(dir, "cache.json"), nodeKey, cfg.ServiceSocket)
	if err = os.WriteFile(cfg.ObserverConfig, []byte(meshConfig), 0600); err != nil {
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
	observerRoster := filepath.Join(filepath.Dir(cfg.ObserverConfig), "roster.json")
	var signed struct {
		Roster struct {
			DomainID string           `json:"domain_id"`
			Nodes    []map[string]any `json:"nodes"`
		} `json:"roster"`
	}
	if raw, err := os.ReadFile(observerRoster); err == nil {
		if json.Unmarshal(raw, &signed) != nil {
			return "", nil
		}
	}
	if signed.Roster.DomainID == "" {
		signed.Roster.DomainID = "gptadmin"
	}
	for _, node := range signed.Roster.Nodes {
		if fmt.Sprint(node["node_id"]) == nodeID {
			return "", nil
		}
	}
	signed.Roster.Nodes = append(signed.Roster.Nodes, map[string]any{"name": name, "node_id": nodeID})
	dir := filepath.Dir(observerRoster)
	members := filepath.Join(dir, "members.json")
	if err := saveMeshConfig(members, signed.Roster.Nodes); err != nil {
		return "", err
	}
	roster, err := meshExecutable("mesh-roster")
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, roster, "publish", dir, signed.Roster.DomainID, members).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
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
			name := "mesh-node"
			if cfg.MeshSocket != "" {
				name = "meshd"
			}
			if bin, err := meshExecutable(name); err == nil {
				runCtx, stop := context.WithCancel(ctx)
				cmd := exec.CommandContext(runCtx, bin, "--config", cfg.ObserverConfig)
				cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
				cmd.WaitDelay = 2 * time.Second
				roster := filepath.Join(filepath.Dir(cfg.ObserverConfig), "roster.json")
				baseline, _ := os.Stat(roster)
				if cmd.Start() == nil {
					done := make(chan error, 1)
					go func() { done <- cmd.Wait() }()
					poll := time.NewTicker(time.Second)
				watch:
					for {
						select {
						case <-done:
							break watch
						case <-poll.C:
							current, err := os.Stat(roster)
							if err == nil && baseline != nil && !os.SameFile(baseline, current) {
								stop()
								<-done
								break watch
							}
						}
					}
					poll.Stop()
				}
				stop()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
}
