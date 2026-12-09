package hub

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

type hubHandoverState struct {
	Status string `json:"status"`
	Action string `json:"action"`
	TS     int64  `json:"ts"`
	Detail string `json:"detail"`
}

func readHubHandoverState() hubHandoverState {
	b, err := os.ReadFile("/run/gptadmin-handover.json")
	if err != nil {
		return hubHandoverState{Status: "idle"}
	}
	var st hubHandoverState
	if json.Unmarshal(b, &st) != nil {
		return hubHandoverState{Status: "unknown", Detail: "invalid handover state"}
	}
	if st.Status == "" {
		st.Status = "idle"
	}
	return st
}

// hubHandoverStatus only observes this process and the legacy local state file.
// In particular, it never invokes an updater or contacts the HAOS controller.
func hubHandoverStatus() map[string]any {
	executable, err := os.Executable()
	runtimeInfo := map[string]any{
		"executable":    executable,
		"build_version": BuildVersion,
		"git_commit":    GitCommit,
	}
	if err != nil {
		runtimeInfo["executable_error"] = err.Error()
	}
	return map[string]any{
		"state":       readHubHandoverState(),
		"state_path":  "/run/gptadmin-handover.json",
		"state_scope": "legacy_local_handover",
		"runtime":     runtimeInfo,
		"hints": map[string]any{
			"local_handover": "Локальный файл описывает только старую передачу между Hub на этом хосте. idle при отсутствии файла не подтверждает готовность обновления или состояние HAOS.",
			"node_update": map[string]any{
				"note":                 "Для установленного versioned Node проверьте текущий пакет, службу и обновление командами ниже на хосте primary. Имя gptadmin-hub.service само по себе не означает старый Hub runtime.",
				"read_only_commands":   []string{"sudo gptadmin node status --name primary", "sudo gptadmin node autoupdate status"},
				"hold_path":            "/var/lib/gptadmin-node/autoupdate/hold.json",
				"hold_note":            "При hold сначала установите исход предыдущего обновления и восстановления; не удаляйте hold и не повторяйте неизвестную операцию вслепую.",
				"manual_update_action": "sudo gptadmin node autoupdate run",
				"manual_update_note":   "Это действие запускает обновление и может перезапустить службу; handover_status его не выполняет.",
			},
			"haos_failover": map[string]any{
				"note":    "HAOS standby использует отдельный promotion controller. Локальная передача и Node updater не координируют его и не подавляют promotion автоматически.",
				"inspect": "Перед обслуживанием отдельно проверьте failover.maintenance_until в настройках HAOS add-on и состояние его контроллера; этот ответ не проверяет HAOS.",
			},
		},
	}
}

func localHealth(url string) map[string]any {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(strings.TrimRight(url, "/") + "/healthz")
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error(), "origin": url}
	}
	defer resp.Body.Close()
	result := map[string]any{"ok": resp.StatusCode >= 200 && resp.StatusCode < 300, "status": resp.StatusCode, "origin": url}
	var payload map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload) == nil {
		for _, key := range []string{"role", "node_id", "writer_id", "mesh_mode", "ordered"} {
			if value, ok := payload[key]; ok {
				result[key] = value
			}
		}
		if payload["ok"] == false {
			result["ok"] = false
		}
	}
	return result
}

// The ordered mesh has one local listener per node, not a local primary/
// standby pair. Probe the configured listener and preserve its actual role;
// fixed legacy ports can belong to a different process or no process at all.
func (s *Server) diagnosticHealth() map[string]any {
	if s.cfg.MeshMode != "ordered" {
		return map[string]any{"primary": localHealth("http://127.0.0.1:9001"), "standby": localHealth("http://127.0.0.1:19001")}
	}
	host, port, err := net.SplitHostPort(s.cfg.Addr)
	if err != nil || port == "" {
		return map[string]any{"mode": "ordered", "local": map[string]any{"ok": false, "error": "invalid configured Hub listener"}}
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return map[string]any{"mode": "ordered", "local": localHealth("http://" + net.JoinHostPort(host, port))}
}

func (s *Server) startHubHandover(actor string) (map[string]any, int) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return map[string]any{"error": "zero-downtime handover requires a system Linux Hub"}, http.StatusNotImplemented
	}
	home := strings.TrimSpace(os.Getenv("GPTADMIN_HOME"))
	if home == "" {
		home = "/opt/gptadmin"
	}
	helper := strings.TrimSpace(os.Getenv("GPTADMIN_HANDOVER_HELPER"))
	if helper == "" {
		helper = filepath.Join(home, "bin", "gptadmin-handover")
	}
	if _, err := os.Stat(helper); err != nil {
		return map[string]any{"error": "handover helper is not installed", "helper": helper}, http.StatusPreconditionFailed
	}
	current := readHubHandoverState()
	if current.Status == "running" {
		return map[string]any{"error": "handover already running", "state": current}, http.StatusConflict
	}
	unit := fmt.Sprintf("gptadmin-handover-api-%d", time.Now().UnixNano())
	cmd := exec.Command("systemd-run", "--unit="+unit, "--on-active=5s", helper, "restart-primary")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return map[string]any{"error": "failed to schedule handover", "detail": string(out)}, http.StatusInternalServerError
	}
	s.mu.Lock()
	s.addAuditLocked("hub_handover_scheduled", map[string]any{"actor": actor, "unit": unit})
	s.mu.Unlock()
	return map[string]any{"accepted": true, "unit": unit, "delay_seconds": 5, "state_path": "/run/gptadmin-handover.json"}, http.StatusAccepted
}

func (s *Server) diagnoseHub() map[string]any {
	s.mu.Lock()
	statuses := map[string]int{}
	kinds := map[string]int{}
	oldestRunning := float64(0)
	runningJobs := 0
	failedJobs := 0
	for _, a := range s.agents {
		if a == nil {
			continue
		}
		statuses[a.Status]++
		kinds[a.Kind]++
	}
	for _, j := range s.shellJobs {
		if j == nil {
			continue
		}
		if j.Status == "running" || j.Status == "queued" {
			runningJobs++
			if oldestRunning == 0 || j.CreatedAt < oldestRunning {
				oldestRunning = j.CreatedAt
			}
		}
		if j.Status == "failed" {
			failedJobs++
		}
	}
	for _, j := range s.relayJobs {
		if j == nil {
			continue
		}
		if j.Status == "running" || j.Status == "queued" {
			runningJobs++
			if oldestRunning == 0 || j.CreatedAt < oldestRunning {
				oldestRunning = j.CreatedAt
			}
		}
		if j.Status == "failed" {
			failedJobs++
		}
	}
	settings := s.hubSettingsLocked()
	revision := s.settingsRevision
	historyCount := len(s.settingsHistory)
	tombstoneCount := len(s.tombstones)
	candidates := s.cleanupCandidatesLocked()
	shellObs := map[string]map[string]any{}
	shellIdentity := map[string]any{}
	desiredBuild := s.hubSettingIntLocked("fleet_desired_build_version")
	if desiredBuild <= 0 {
		desiredBuild = intFromAny(BuildVersion)
	}
	selfRepairEnabled := s.hubSettingBoolLocked("fleet_auto_update_enabled")
	outdatedAgents := []string{}
	failedRepairAgents := []string{}
	totals := map[string]int64{"storage_bytes": 0, "spool_bytes": 0, "outbox_depth": 0, "outbox_retry_attempts": 0, "queue_poll_errors": 0, "outbox_retry_failures": 0, "outbox_delivered": 0}
	for id, a := range s.agents {
		if a == nil || a.Kind != "virtual_shell" || a.Meta == nil {
			continue
		}
		shellIdentity[id] = shellIdentityView(a.Meta)
		item := map[string]any{}
		for _, key := range []string{"storage_bytes", "spool_bytes", "outbox_depth", "outbox_retry_attempts", "queue_poll_count", "queue_poll_errors", "queue_poll_latency_ms", "outbox_retry_failures", "outbox_delivered"} {
			if v, ok := a.Meta[key]; ok {
				item[key] = v
				if _, sum := totals[key]; sum {
					totals[key] += int64(intFromAny(v))
				}
			}
		}
		if len(item) > 0 {
			shellObs[id] = item
		}
		build := intFromAny(a.Meta["build_version"])
		if desiredBuild > 0 && build > 0 && build < desiredBuild {
			outdatedAgents = append(outdatedAgents, id)
		}
		if firstString(a.Meta, "self_repair_state") == "failed" {
			failedRepairAgents = append(failedRepairAgents, id)
		}
	}
	candidateEligible := 0
	for _, item := range candidates {
		if item["eligible"] == true {
			candidateEligible++
		}
	}
	s.mu.Unlock()
	warnings := []string{}
	if statuses["stale"] > 0 {
		warnings = append(warnings, fmt.Sprintf("%d stale agents", statuses["stale"]))
	}
	if failedJobs > 0 {
		warnings = append(warnings, fmt.Sprintf("%d failed jobs retained", failedJobs))
	}
	if candidateEligible > 0 {
		warnings = append(warnings, fmt.Sprintf("%d stale MCP eligible for cleanup", candidateEligible))
	}
	if len(outdatedAgents) > 0 {
		warnings = append(warnings, fmt.Sprintf("%d ShellMCP agents below desired build %d", len(outdatedAgents), desiredBuild))
	}
	if len(failedRepairAgents) > 0 {
		warnings = append(warnings, fmt.Sprintf("%d ShellMCP self-repair failures", len(failedRepairAgents)))
	}
	sort.Strings(warnings)
	return map[string]any{
		"ok":                  true,
		"build":               map[string]any{"version": BuildVersion, "git_commit": GitCommit},
		"health":              s.diagnosticHealth(),
		"handover":            readHubHandoverState(),
		"agents":              map[string]any{"total": lenFromCounts(statuses), "by_status": statuses, "by_kind": kinds},
		"jobs":                map[string]any{"running_or_queued": runningJobs, "failed_retained": failedJobs, "oldest_running_created_at": oldestRunning},
		"settings":            map[string]any{"revision": revision, "history_count": historyCount, "values": settings},
		"registry":            map[string]any{"cleanup_candidates": len(candidates), "cleanup_eligible": candidateEligible, "tombstones": tombstoneCount},
		"shell_observability": map[string]any{"totals": totals, "by_agent": shellObs},
		"shell_identity":      shellIdentity,
		"self_repair":         map[string]any{"enabled": selfRepairEnabled, "desired_build": desiredBuild, "release_repo": "megamen32/gptadmin_opensource", "outdated_agents": outdatedAgents, "failed_agents": failedRepairAgents},
		"warnings":            warnings,
		"checked_at":          s.now().Format(time.RFC3339),
	}
}

func lenFromCounts(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}
