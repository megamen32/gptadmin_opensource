package hub

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// contextPluginFiles is the generated, read-only projection of the repository
// plugins. The canonical files live outside the Go module.
//
//go:embed context_plugins
var contextPluginFiles embed.FS

type contextHintInput struct {
	OuterCode   string
	InnerCode   string
	Tool        string
	TargetKind  string
	AgentStatus string
	OS          string
	TimedOut    bool
	Cmd         string
	HTTPStatus  int
	NoExecution bool
}

type contextHintFacts struct {
	OS   string
	Tool string
	Cmd  string
}

type contextHintWhen struct {
	Events       []string `json:"events,omitempty"`
	OS           []string `json:"os,omitempty"`
	Tools        []string `json:"tools,omitempty"`
	CommandWords []string `json:"command_words,omitempty"`
}

type contextHintRule struct {
	ID    string          `json:"id"`
	Skill string          `json:"skill"`
	When  contextHintWhen `json:"when"`
	Hint  string          `json:"hint"`
}

type contextPluginSidecar struct {
	Version int               `json:"version"`
	Hints   []contextHintRule `json:"hints"`
}

type contextPluginManifest struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
}

type contextPlugin struct {
	Name        string
	Version     string
	Description string
	Skills      map[string]string
	Hints       []contextHintRule
}

type resolvedContextHint struct {
	ID       string
	Text     string
	Plugin   string
	Version  string
	SkillURI string
}

func normalizeHintEvent(in contextHintInput) (string, bool) {
	if in.OuterCode == "forbidden" || in.HTTPStatus == http.StatusUnauthorized || in.HTTPStatus == http.StatusForbidden {
		return "authorization_denied", true
	}
	// Explicit client-side gate refusals cannot diagnose the executor.
	if in.NoExecution && in.HTTPStatus >= 400 && in.HTTPStatus < 500 {
		return "", false
	}
	// An offline executor does not resolve an already uncertain operation.
	if in.OuterCode == "task_outcome_unknown" || in.InnerCode == "task_outcome_unknown" {
		return "operation_outcome_unknown", true
	}
	if in.Tool == "shell_exec" && in.TimedOut {
		return "command_timeout", true
	}
	if in.InnerCode == "executor_queue_unavailable" {
		return "executor_unreachable", true
	}
	if (in.OuterCode == "failed" || in.OuterCode == "timeout" || in.OuterCode == "nonterminal" || in.OuterCode == "queued") &&
		(in.AgentStatus == "offline" || in.AgentStatus == "stale") {
		return "executor_unreachable", true
	}
	if in.OuterCode == "privilege_unavailable" || in.InnerCode == "privilege_unavailable" {
		return "privilege_unavailable", true
	}
	return "", false
}

func resolveHints(event string, facts contextHintFacts, plugins []contextPlugin, disabled map[string]bool) []resolvedContextHint {
	if event == "" || event == "authorization_denied" {
		return nil
	}
	seen := map[string]bool{}
	var out []resolvedContextHint
	for _, plugin := range plugins {
		if disabled[plugin.Name] {
			continue
		}
		for _, rule := range plugin.Hints {
			if seen[rule.ID] || !contextHintMatches(rule.When, event, facts) {
				continue
			}
			seen[rule.ID] = true
			out = append(out, resolvedContextHint{ID: rule.ID, Text: rule.Hint, Plugin: plugin.Name, Version: plugin.Version, SkillURI: contextHintSkillURI(plugin.Name, rule.Skill)})
		}
	}
	return out
}

func contextHintMatches(when contextHintWhen, event string, facts contextHintFacts) bool {
	return contextHintListMatches(when.Events, event) &&
		contextHintListMatches(when.OS, normalizeHintOS(facts.OS)) &&
		contextHintListMatches(when.Tools, facts.Tool) &&
		contextHintCommandMatches(when.CommandWords, facts.Cmd)
}

func contextHintListMatches(values []string, value string) bool {
	if len(values) == 0 {
		return true
	}
	for _, candidate := range values {
		if strings.EqualFold(strings.TrimSpace(candidate), value) {
			return true
		}
	}
	return false
}

func contextHintCommandMatches(values []string, cmd string) bool {
	if len(values) == 0 {
		return true
	}
	tokens := strings.FieldsFunc(cmd, func(r rune) bool {
		return !(r == '_' || r == '-' || r == '/' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
	for _, token := range tokens {
		base := path.Base(token)
		for _, candidate := range values {
			if strings.EqualFold(base, strings.TrimSpace(candidate)) {
				return true
			}
		}
	}
	return false
}

func normalizeHintOS(value string) string {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(fields[0])
}

func contextHintSkillURI(plugin, skill string) string {
	return "gptadmin://plugins/" + strings.Trim(plugin, "/") + "/skills/" + strings.Trim(skill, "/")
}

func loadContextPlugins() []contextPlugin {
	plugins, err := loadContextPluginsFromFS(contextPluginFiles)
	if err != nil {
		return nil
	}
	return plugins
}

func loadContextPluginsFromFS(root fs.FS) ([]contextPlugin, error) {
	type pluginFileSet struct {
		manifest string
		sidecar  string
		skills   map[string]string
	}
	byDir := map[string]*pluginFileSet{}
	err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		dir := path.Dir(name)
		files := byDir[dir]
		if files == nil {
			files = &pluginFileSet{skills: map[string]string{}}
			byDir[dir] = files
		}
		switch path.Base(name) {
		case "plugin.json":
			files.manifest = name
		case "gptadmin-context.json":
			files.sidecar = name
		case "SKILL.md":
			if skillsIndex := strings.Index(name, "/skills/"); skillsIndex >= 0 {
				pluginDir := name[:skillsIndex]
				pluginFiles := byDir[pluginDir]
				if pluginFiles == nil {
					pluginFiles = &pluginFileSet{skills: map[string]string{}}
					byDir[pluginDir] = pluginFiles
				}
				pluginFiles.skills[path.Base(path.Dir(name))] = name
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var dirs []string
	for dir, files := range byDir {
		if files.manifest != "" && files.sidecar != "" {
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	plugins := make([]contextPlugin, 0, len(dirs))
	for _, dir := range dirs {
		files := byDir[dir]
		var manifest contextPluginManifest
		if err := readJSONFS(root, files.manifest, &manifest); err != nil {
			return nil, err
		}
		var sidecar contextPluginSidecar
		if err := readJSONFS(root, files.sidecar, &sidecar); err != nil {
			return nil, err
		}
		if manifest.Name == "" || sidecar.Version < 1 {
			return nil, fs.ErrInvalid
		}
		plugin := contextPlugin{Name: manifest.Name, Version: manifest.Version, Description: manifest.Description, Skills: map[string]string{}}
		if plugin.Version == "" {
			plugin.Version = "1"
		}
		for skill, file := range files.skills {
			data, err := fs.ReadFile(root, file)
			if err != nil {
				return nil, err
			}
			plugin.Skills[skill] = string(data)
		}
		for _, rule := range sidecar.Hints {
			if rule.ID == "" || rule.Skill == "" || rule.Hint == "" || utf8.RuneCountInString(rule.Hint) > 300 {
				return nil, fs.ErrInvalid
			}
			plugin.Hints = append(plugin.Hints, rule)
		}
		plugins = append(plugins, plugin)
	}
	return plugins, nil
}

func readJSONFS(root fs.FS, name string, value any) error {
	data, err := fs.ReadFile(root, name)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

var embeddedContextPlugins struct {
	sync.Once
	plugins []contextPlugin
}

func embeddedContextPluginList() []contextPlugin {
	embeddedContextPlugins.Do(func() { embeddedContextPlugins.plugins = loadContextPlugins() })
	return embeddedContextPlugins.plugins
}

func isContextPluginResourceURI(uri string) bool {
	return strings.HasPrefix(uri, "gptadmin://plugins/") && strings.Contains(uri, "/skills/")
}

func contextPluginResource(uri string) (contextPlugin, string, bool) {
	if !isContextPluginResourceURI(uri) {
		return contextPlugin{}, "", false
	}
	value := strings.TrimPrefix(uri, "gptadmin://plugins/")
	pluginName, skill, ok := strings.Cut(value, "/skills/")
	if !ok || pluginName == "" || skill == "" {
		return contextPlugin{}, "", false
	}
	for _, plugin := range embeddedContextPluginList() {
		if plugin.Name == pluginName {
			if _, ok := plugin.Skills[skill]; ok {
				return plugin, skill, true
			}
		}
	}
	return contextPlugin{}, "", false
}

func contextPluginResourceRead(uri string) map[string]any {
	plugin, skill, ok := contextPluginResource(uri)
	if !ok {
		return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "unknown Bez Hands context skill"}}}
	}
	return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/markdown", "text": plugin.Skills[skill]}}}
}

// Static skill references are caller/content-bound and reconstructed from the
// embedded catalog. Discovery must never evict a completed execution result.
func contextPluginReadID(r *http.Request, uri, text string) string {
	return "skill_" + sha256Hex([]byte(operationPrincipal(r)+"\x00"+uri+"\x00"+text))
}

func (s *Server) contextPluginReadForRequest(r *http.Request, uri string) map[string]any {
	if err := authorizeToolCall(r, "hub", "expand"); err != nil {
		return nil
	}
	plugin, skill, ok := contextPluginResource(uri)
	if !ok {
		return nil
	}
	id := contextPluginReadID(r, uri, plugin.Skills[skill])
	return map[string]any{"target": "hub", "tool": "expand", "args": map[string]any{"id": id, "limit": 16000}}
}

func (s *Server) contextPluginOperationForRequest(r *http.Request, id string) (tokenOperation, bool) {
	if !strings.HasPrefix(id, "skill_") || len(id) != len("skill_")+64 || authorizeToolCall(r, "hub", "expand") != nil {
		return tokenOperation{}, false
	}
	for _, plugin := range embeddedContextPluginList() {
		for skill, text := range plugin.Skills {
			uri := contextHintSkillURI(plugin.Name, skill)
			if id != contextPluginReadID(r, uri, text) {
				continue
			}
			data, err := json.Marshal(contextPluginResourceRead(uri))
			if err != nil {
				return tokenOperation{}, false
			}
			// This transient record reuses pagination, never the recovery store.
			return tokenOperation{Principal: operationPrincipal(r), Target: "hub", Facade: "expand", Origin: "expand", Created: time.Now(), Data: data}, true
		}
	}
	return tokenOperation{}, false
}

func (s *Server) contextHintInput(target, tool string, args, payload, response map[string]any, status int) contextHintInput {
	in := contextHintInput{
		OuterCode:   firstString(payload, "status"),
		InnerCode:   firstString(mapValue(response["error"]), "code"),
		Tool:        tool,
		HTTPStatus:  status,
		NoExecution: response["executed"] == false || response["dispatched"] == false || payload["executed"] == false || payload["dispatched"] == false,
		TimedOut:    contextHintValueTimedOut(payload) || contextHintValueTimedOut(response),
		Cmd:         contextHintCommand(args),
	}
	if in.InnerCode == "" {
		in.InnerCode = firstString(response, "code")
	}
	s.mu.Lock()
	if agent := s.agents[target]; agent != nil {
		in.TargetKind = agent.Kind
		in.OS = firstString(agent.Meta, "os")
		in.AgentStatus = agent.Status
		if in.AgentStatus != "offline" && in.AgentStatus != "stale" && agent.LastSeen > 0 {
			in.AgentStatus = s.agentLifecycleStatusLocked(agent.LastSeen)
		}
	}
	s.mu.Unlock()
	return in
}

func contextHintCommand(args map[string]any) string {
	if command := firstString(args, "cmd", "command"); command != "" {
		return command
	}
	var values []string
	switch argv := args["argv"].(type) {
	case []string:
		values = argv
	case []any:
		for _, value := range argv {
			if text, ok := value.(string); ok {
				values = append(values, text)
			}
		}
	}
	return strings.Join(values, " ")
}

func contextHintValueTimedOut(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		if truthyAny(typed["timed_out"]) {
			return true
		}
		for _, child := range typed {
			if contextHintValueTimedOut(child) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if contextHintValueTimedOut(child) {
				return true
			}
		}
	}
	return false
}

func contextHintDisabled(value string) map[string]bool {
	disabled := map[string]bool{}
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			disabled[item] = true
		}
	}
	return disabled
}

func (s *Server) contextHintsForRequest(r *http.Request, inputs []contextHintInput) []map[string]any {
	if len(inputs) == 0 {
		return nil
	}
	s.mu.Lock()
	disabled := contextHintDisabled(s.hubSettingStringLocked("context_hints_disabled"))
	s.mu.Unlock()
	plugins := embeddedContextPluginList()
	seen := map[string]bool{}
	var out []map[string]any
	for _, input := range inputs {
		event, ok := normalizeHintEvent(input)
		if !ok {
			continue
		}
		facts := contextHintFacts{OS: input.OS, Tool: input.Tool, Cmd: input.Cmd}
		for _, hint := range resolveHints(event, facts, plugins, disabled) {
			if seen[hint.ID] || !s.claimContextHint(r, hint) {
				continue
			}
			seen[hint.ID] = true
			item := map[string]any{"id": hint.ID, "text": hint.Text, "skill_uri": hint.SkillURI}
			if read := s.contextPluginReadForRequest(r, hint.SkillURI); read != nil {
				item["read"] = read
			}
			out = append(out, item)
		}
	}
	return out
}

func (s *Server) claimContextHint(r *http.Request, hint resolvedContextHint) bool {
	receiptKey := instructionReceiptKey(r)
	if receiptKey == "" {
		return true
	}
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%s", receiptKey, hint.Plugin, hint.ID, hint.Version)
	now := time.Now()
	s.contextHintMu.Lock()
	defer s.contextHintMu.Unlock()
	if s.contextHintDelivered == nil {
		s.contextHintDelivered = map[string]time.Time{}
	}
	if delivered, ok := s.contextHintDelivered[key]; ok && now.Sub(delivered) < instructionRepeatWindow {
		return false
	}
	if len(s.contextHintDelivered) >= instructionReceiptLimit {
		for existing, delivered := range s.contextHintDelivered {
			if now.Sub(delivered) >= instructionRepeatWindow {
				delete(s.contextHintDelivered, existing)
			}
		}
		if len(s.contextHintDelivered) >= instructionReceiptLimit {
			s.contextHintDelivered = map[string]time.Time{}
		}
	}
	s.contextHintDelivered[key] = now
	return true
}

func contextPluginSearchRows() []map[string]any {
	var rows []map[string]any
	for _, plugin := range embeddedContextPluginList() {
		for skill := range plugin.Skills {
			uri := contextHintSkillURI(plugin.Name, skill)
			rows = append(rows, map[string]any{
				"target":      "hub",
				"name":        "context_skill/" + plugin.Name + "/" + skill,
				"title":       skill,
				"description": plugin.Description,
				"labels":      "context plugin skill " + plugin.Name + " " + skill,
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
				"context_skill": map[string]any{
					"plugin":        plugin.Name,
					"skill":         skill,
					"uri":           uri,
					"protocol_read": map[string]any{"method": "resources/read", "uri": uri},
				},
			})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return firstString(rows[i], "name") < firstString(rows[j], "name") })
	return rows
}
