package hub

import (
	"os"
	"strings"
)

// hubLogsHint tells an operator or AI where this Hub's own log lines live.
// Under systemd with LogNamespace= a plain `journalctl -u` shows nothing,
// which looks like "the Hub does not log". GPTADMIN_LOGS_HINT overrides it.
func hubLogsHint(getenv func(string) string) string {
	if hint := strings.TrimSpace(getenv("GPTADMIN_LOGS_HINT")); hint != "" {
		return hint
	}
	if getenv("INVOCATION_ID") == "" {
		return ""
	}
	raw, _ := os.ReadFile("/proc/self/cgroup")
	unit := systemdUnitFromCgroup(string(raw))
	if unit == "" {
		unit = "gptadmin-hub"
	}
	if ns := strings.TrimSpace(getenv("GPTADMIN_LOG_NAMESPACE")); ns != "" {
		return "journalctl --namespace=" + ns + " -u " + unit
	}
	return "journalctl -u " + unit
}

// systemdUnitFromCgroup returns the .service owning this process, e.g.
// "0::/system.slice/system-gptadmin\x2dnode.slice/gptadmin-node@node-100.service".
func systemdUnitFromCgroup(cgroup string) string {
	for _, line := range strings.Split(cgroup, "\n") {
		parts := strings.Split(strings.TrimSpace(line), "/")
		for i := len(parts) - 1; i >= 0; i-- {
			if strings.HasSuffix(parts[i], ".service") {
				return parts[i]
			}
		}
	}
	return ""
}
