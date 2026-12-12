package hub

import (
	"os"
	"regexp"
	"strings"
)

type hubJournalSource struct {
	Unit      string `json:"unit"`
	Namespace string `json:"namespace,omitempty"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

var hubJournalUnit = regexp.MustCompile(`^gptadmin-(hub|node@[A-Za-z0-9_.-]+)\.service$`)
var hubJournalNamespace = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func resolveHubJournalSource(getenv func(string) string, cgroup string) hubJournalSource {
	if getenv("INVOCATION_ID") == "" {
		return hubJournalSource{Reason: "not_systemd"}
	}
	unit := systemdUnitFromCgroup(cgroup)
	if !hubJournalUnit.MatchString(unit) {
		return hubJournalSource{Reason: "unknown_unit"}
	}
	namespace := strings.TrimSpace(getenv("GPTADMIN_LOG_NAMESPACE"))
	if namespace != "" && !hubJournalNamespace.MatchString(namespace) {
		return hubJournalSource{Reason: "invalid_namespace"}
	}
	return hubJournalSource{Unit: unit, Namespace: namespace, Available: true}
}

func currentHubJournalSource(getenv func(string) string) hubJournalSource {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return hubJournalSource{Reason: "cgroup_unavailable"}
	}
	return resolveHubJournalSource(getenv, string(raw))
}

func (source hubJournalSource) journalArgs(limit string) []string {
	args := []string{"--unit=" + source.Unit, "--lines=" + limit, "--output=json", "--no-pager"}
	if source.Namespace != "" {
		args = append(args, "--namespace="+source.Namespace)
	}
	return args
}

// The environment override remains a display-only hint, not an executable
// command. Unknown sources are not reported as successfully empty journals.
func hubLogsHint(getenv func(string) string) string {
	if hint := strings.TrimSpace(getenv("GPTADMIN_LOGS_HINT")); hint != "" {
		return hint
	}
	source := currentHubJournalSource(getenv)
	if !source.Available {
		return ""
	}
	if source.Namespace != "" {
		return "journalctl --namespace=" + source.Namespace + " -u " + source.Unit
	}
	return "journalctl -u " + source.Unit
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
