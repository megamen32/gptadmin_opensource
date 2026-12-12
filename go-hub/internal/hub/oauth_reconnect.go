package hub

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

type oauthReconnectChoice struct {
	ID       string                `json:"id"`
	Action   string                `json:"action"`
	Before   string                `json:"before"`
	Expires  int64                 `json:"expires"`
	Grant    *oauthOnboardingGrant `json:"grant,omitempty"`
	Existing bool                  `json:"existing,omitempty"`
}

var errOAuthReconnectChanged = errors.New("connection or profile changed; restart authorization")

func oauthReconnectFingerprint(value any) string {
	b, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func oauthReconnectBefore(client oauthClientMetadata, profiles map[string]AccessProfile) string {
	return oauthReconnectFingerprint([]any{client, profiles[client.ProfileID], profiles[oauthReconnectDelegateID(client.Delegate)]})
}

func oauthReconnectDelegateID(delegate *oauthDelegation) string {
	if delegate == nil {
		return ""
	}
	return delegate.ProfileID
}

func oauthReconnectEligible(client oauthClientMetadata, form url.Values) bool {
	return client.CreatedAt > 0 && !client.FirstGrant && !client.Revoked && oauthOnboardingPKCE(form) && slices.Contains(client.RedirectURIs, form.Get("redirect_uri"))
}

func (s *Server) signOAuthReconnect(r *http.Request, form url.Values, choice oauthReconnectChoice) string {
	payload, _ := json.Marshal(choice)
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := s.adminSessionMAC("oauth-reconnect\x00" + s.oauthConsentToken(form) + "\x00" + s.oauthOnboardingToken(r, form) + "\x00" + encoded)
	return encoded + "." + base64.RawURLEncoding.EncodeToString(mac)
}

func (s *Server) readOAuthReconnect(r *http.Request) (oauthReconnectChoice, bool) {
	var choice oauthReconnectChoice
	signed := r.PostForm.Get("reconnect_token")
	if len(signed) > oauthClientsStateMaxBytes {
		return choice, false
	}
	encoded, _, found := strings.Cut(signed, ".")
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if !found || err != nil || json.Unmarshal(payload, &choice) != nil || s.now().Unix() >= choice.Expires {
		return choice, false
	}
	return choice, hmac.Equal([]byte(signed), []byte(s.signOAuthReconnect(r, r.PostForm, choice)))
}

func oauthReconnectCanCustomize(client oauthClientMetadata) bool {
	// An administrator-assigned profile remains the ceiling for this client.
	return client.ProfileID == "" || client.ProfileID == client.ConsentProfileID
}

func oauthReconnectProfileAllowed(client oauthClientMetadata, p AccessProfile, scope string) bool {
	if p.Version < 1 || (!oauthReconnectCanCustomize(client) && client.ProfileID != p.ID) {
		return false
	}
	if p.AccessMode == accessModeFull && !scopeCanExec(scope) {
		return false
	}
	for _, target := range p.AllowedTargets {
		if target != "hub" && (p.TargetIdentities[target] == "" || strings.HasPrefix(target, "control:")) {
			return false
		}
	}
	return p.TargetGroup == nil
}

func scopeCanExec(scope string) bool {
	return requestAccessMode(requestWithAuthClaims(&http.Request{}, map[string]any{"scope": scope})) == accessModeFull
}

// oauthReconnectControls renders the rights of an existing connection on the
// rights screen. One decision, three mutually exclusive choices: keep the
// current rights (default), pick an approved profile, or set them by hand.
// The signed token pins the connection state the owner is looking at.
// oauthReconnectControls renders the rights of an existing connection on the
// rights screen. One decision, three mutually exclusive choices: keep the
// current rights (default), pick an approved profile, or set them by hand.
// The signed-in owner is the administrator, so every usable profile and the
// manual block are offered even when a profile was assigned to the
// connection. The signed token pins the connection state the owner sees.
// oauthRightsSummary is pure: the plain-language lines of one profile as the
// rights screen shows them.
type oauthRightsSummary struct {
	Commands, Files, Machines, Manage string
	Fleet                             bool
}

func oauthProfileSummary(profile AccessProfile, agents map[string]Agent) oauthRightsSummary {
	allows := func(tool string) bool {
		return slices.Contains(profile.AllowedTools, "*") || slices.Contains(profile.AllowedTools, tool) ||
			slices.ContainsFunc(profile.AllowedTools, func(entry string) bool { return strings.HasSuffix(entry, "/"+tool) || strings.HasSuffix(entry, "/*") })
	}
	readOnly := profile.AccessMode == accessModeReadonly || profile.ApprovalMode == approvalModeReadOnly
	summary := oauthRightsSummary{Commands: "не запускать", Files: "нет доступа", Manage: "не управляет", Fleet: profile.ApprovedFleet}
	if allows("shell_exec") {
		summary.Commands = "запускать"
	}
	if allows("file_editor") || allows("file_transfer") || allows("system_inspect") {
		summary.Files = "читать и изменять"
		if readOnly || slices.ContainsFunc(profile.ToolRules, func(rule AccessToolRule) bool {
			return rule.Tool == "file_editor" && len(rule.Actions) != 0
		}) {
			summary.Files = "только читать"
		}
	}
	if allows("access_clients") {
		summary.Manage = "управляет"
	}
	summary.Machines = oauthProfileMachines(profile, agents)
	return summary
}

func oauthProfileMachines(profile AccessProfile, agents map[string]Agent) string {
	if profile.ApprovedFleet {
		return "все машины флота, включая новые"
	}
	var names []string
	for _, target := range profile.AllowedTargets {
		machine := strings.TrimPrefix(strings.TrimPrefix(target, "shell:"), "file:")
		if machine == "hub" || machine == "*" || slices.Contains(names, machine) {
			continue
		}
		if agent, known := agents[target]; known && agent.Name != "" {
			machine = agent.Name
		} else if machine == strings.TrimPrefix(target, "file:") && strings.HasPrefix(target, "file:") {
			continue
		}
		names = append(names, machine)
	}
	if len(names) == 0 {
		return "без доступа к машинам"
	}
	return strings.Join(names, ", ")
}

// oauthReconnectControls renders the rights of an existing connection on the
// rights screen. One decision, three mutually exclusive choices: keep the
// current rights (default), pick a ready-made access (full owner access is
// always first), or set the rights by hand. The signed-in owner is the
// administrator, so every usable profile and the manual block are offered
// even when a profile was assigned to the connection. The signed token pins
// the connection state the owner sees.
func (s *Server) oauthReconnectControls(r *http.Request, form url.Values, scope string, snapshot *oauthConsentSnapshot) string {
	client, profiles, agents := snapshot.client, snapshot.profiles, snapshot.agents
	choice := oauthReconnectChoice{ID: newID(), Action: oauthReconnectChange, Before: oauthReconnectBefore(client, profiles), Expires: s.now().Add(5 * time.Minute).Unix()}
	rightsTable := func(summary oauthRightsSummary) string {
		return `<table class="rights"><tr><td>Машины</td><td>` + html.EscapeString(summary.Machines) + `</td></tr><tr><td>Команды</td><td>` + html.EscapeString(summary.Commands) +
			`</td></tr><tr><td>Файлы</td><td>` + html.EscapeString(summary.Files) + `</td></tr><tr><td>Другие подключения</td><td>` + html.EscapeString(summary.Manage) + `</td></tr></table>`
	}
	var options, descriptions strings.Builder
	fmt.Fprintf(&options, `<option value="%s" data-fleet="true">Полный доступ владельца</option>`, oauthReconnectOwner)
	descriptions.WriteString(`<div class="profile-desc" data-profile="` + oauthReconnectOwner + `">` + rightsTable(oauthRightsSummary{Commands: "запускать", Files: "читать и изменять, без ограничения по папкам", Machines: "все машины флота, включая новые", Manage: "управляет", Fleet: true}) + `</div>`)
	for _, id := range sortedOAuthKeys(profiles) {
		profile := profiles[id]
		if profile.Version < 1 {
			continue
		}
		fmt.Fprintf(&options, `<option value="%s" data-fleet="%t">%s</option>`, html.EscapeString(id), profile.ApprovedFleet, html.EscapeString(profile.Name))
		descriptions.WriteString(`<div class="profile-desc" data-profile="` + html.EscapeString(id) + `" hidden>` + rightsTable(oauthProfileSummary(profile, agents)) + `</div>`)
	}
	mode := accessModeReadonly
	if scopeCanExec(scope) {
		mode = accessModeFull
	}
	controls := reconnectHidden("reconnect_action", oauthReconnectChange) + reconnectHidden("reconnect_token", s.signOAuthReconnect(r, form, choice)) +
		`<p>Текущие права показаны выше. Оставьте их или выберите другое — новое подействует сразу после подтверждения.</p>
<fieldset><legend>Что сделать с правами</legend>
<label><input type="radio" name="reconnect_choice" value="keep" checked> Оставить текущие права</label>
<label><input type="radio" name="reconnect_choice" value="profile"> Взять готовый профиль</label>
<div id="reconnect-profile" hidden><label>Профиль <select id="reconnect-profile-select" name="reconnect_profile" disabled>` + options.String() + `</select></label>
<div id="reconnect-profile-about" hidden>` + descriptions.String() + `</div>
<div id="reconnect-fleet" hidden><label><input type="checkbox" name="reconnect_fleet_ack" disabled> Профиль охватывает все машины флота: новые машины получат доступ сразу после одобрения, без нового подтверждения. Подтверждаю.</label></div></div>
<label><input type="radio" name="reconnect_choice" value="custom"> Настроить права вручную</label>
<div id="reconnect-custom" hidden><p>Отметьте «Использовать эти права для этого подключения» и задайте права ниже — они заменят текущие.</p>` +
		s.renderOAuthOnboardingControls(r, form, mode, agents, profiles) + renderOAuthTransferControls(agents, mode == accessModeFull) + `</div>
</fieldset>
<p class="error" id="reconnect-error" role="alert" hidden></p>
<script>
document.addEventListener('DOMContentLoaded', () => {
 const profile = document.getElementById('reconnect-profile');
 const select = document.getElementById('reconnect-profile-select');
 const custom = document.getElementById('reconnect-custom');
 const fleet = document.getElementById('reconnect-fleet');
 const chosen = () => Array.from(document.querySelectorAll('input[name="reconnect_choice"]')).find(input => input.checked);
 const explain = text => { const note = document.getElementById('reconnect-error'); note.textContent = text; note.hidden = false; };
 const show = () => {
  if (!chosen()) return;
  const mode = chosen().value;
  profile.hidden = mode !== 'profile';
  for (const field of profile.querySelectorAll('select,input')) field.disabled = profile.hidden;
  const picked = select.selectedOptions[0];
  for (const block of document.querySelectorAll('.profile-desc')) block.hidden = !picked || block.dataset.profile !== picked.value;
  document.getElementById('reconnect-profile-about').hidden = !picked || picked.value === '';
  const wide = !profile.hidden && picked && picked.dataset.fleet === 'true';
  fleet.hidden = !wide;
  const ack = fleet.querySelector('input');
  ack.disabled = !wide; ack.required = !!wide;
  if (!wide) ack.checked = false;
  if (custom) {
   custom.hidden = mode !== 'custom';
   if (mode !== 'custom') document.getElementById('customize').checked = false;
  }
 };
 document.querySelector('form').addEventListener('change', show);
 document.querySelector('form').addEventListener('submit', event => {
  const mode = chosen() ? chosen().value : 'keep';
  if (mode === 'profile' && select.value === '') {
   event.preventDefault();
   explain('Выберите профиль или вернитесь к текущим правам.');
  }
  if (mode === 'custom') {
   const transfer = document.getElementById('reconnect_transfer');
   if (!(transfer && transfer.checked) && !document.getElementById('customize').checked) {
    event.preventDefault();
    explain('Отметьте «Использовать эти права для этого подключения» или набор прав для передачи файлов.');
   }
  }
 });
 show();
});
</script>`
	return controls
}

func reconnectHidden(name, value string) string {
	return `<input type="hidden" name="` + name + `" value="` + html.EscapeString(value) + `">`
}

func renderOAuthTransferControls(agents map[string]Agent, writable bool) string {
	var machines strings.Builder
	for _, target := range sortedOAuthKeys(agents) {
		agent := agents[target]
		id := oauthMachineIdentity(target, agents)
		if id == "" || intFromAny(agent.Meta["filesystem_acl_version"]) < 1 {
			continue
		}
		fmt.Fprintf(&machines, `<fieldset><legend>%s</legend><label><input type="checkbox" name="reconnect_stat" value="%s"> file_transfer: stat (чтение)</label>`, html.EscapeString(agent.Name), id)
		if writable {
			fmt.Fprintf(&machines, `<label><input type="checkbox" name="reconnect_upload" value="%s"> file_transfer: загрузка файлов на машину</label>`, id)
		}
		fmt.Fprintf(&machines, `<label><input type="checkbox" name="reconnect_resources" value="%s"> system_resource_summary: состояние машины</label></fieldset>`, id)
	}
	if machines.Len() == 0 {
		return ""
	}
	writeRoots := ""
	if writable {
		writeRoots = `<label>Папки для загрузки файлов <textarea name="reconnect_write_roots" rows="2"></textarea></label>`
	}
	return `<details><summary>Точный доступ к передаче файлов и сведениям о машинах</summary><label><input type="checkbox" name="reconnect_transfer"> Использовать этот набор прав</label>` + machines.String() + `<p>Абсолютные папки, по одной на строку. Каждый список применяется только к машинам с выбранным действием.</p><label>Папки для stat <textarea name="reconnect_read_roots" rows="2"></textarea></label>` + writeRoots + `</details>`
}

func oauthTransferProfile(form url.Values, agents map[string]Agent, scope string) (*oauthOnboardingGrant, error) {
	stat, upload, resources := form["reconnect_stat"], form["reconnect_upload"], form["reconnect_resources"]
	if len(upload) > 0 && !scopeCanExec(scope) {
		return nil, errors.New("this OAuth request does not permit file uploads")
	}
	picked := append(slices.Clone(stat), upload...)
	picked = append(picked, resources...)
	slices.Sort(picked)
	p := AccessProfile{
		ID: "oauth-" + newID(), Name: "OAuth: exact file transfer and machine access", Version: 1, UpdatedAt: time.Now().UTC(),
		AccessMode: accessModeReadonly, ApprovalMode: approvalModeUnrestricted,
		AllowedTargets: []string{"hub"}, AllowedTools: []string{"ro", "discover", "schema", "job"}, TargetIdentities: map[string]string{},
	}
	if err := pinOAuthMachines(&p, agents, url.Values{"machine": slices.Compact(picked)}, false); err != nil {
		return nil, err
	}
	read, err := oauthTransferRoots(form.Get("reconnect_read_roots"), len(stat) != 0)
	if err != nil {
		return nil, err
	}
	write, err := oauthTransferRoots(form.Get("reconnect_write_roots"), len(upload) != 0)
	if err != nil {
		return nil, err
	}
	if len(stat)+len(upload) > 0 {
		p.AllowedTools = append(p.AllowedTools, "file_transfer")
		p.ReadRoots = &read
	}
	if len(upload) > 0 {
		p.AccessMode, p.WriteRoots = accessModeFull, &write
		p.AllowedTools = append(p.AllowedTools, "exec")
	}
	if len(resources) > 0 {
		p.AllowedTools = append(p.AllowedTools, "system_resource_summary")
	}
	for _, target := range p.AllowedTargets[1:] {
		shell := "shell:" + strings.SplitN(target, ":", 2)[1]
		id := p.TargetIdentities[shell]
		if intFromAny(agents[shell].Meta["filesystem_acl_version"]) < 1 {
			return nil, errors.New("selected machine does not enforce folder limits")
		}
		if containsString(resources, id) && target == shell {
			p.ToolRules = append(p.ToolRules, AccessToolRule{Target: target, Tool: "system_resource_summary", ReadOnly: true})
		}
		var actions []string
		if containsString(stat, id) {
			actions = append(actions, "stat")
		}
		if containsString(upload, id) {
			actions = append(actions, "upload_begin", "upload_chunk", "upload_status", "upload_commit", "upload_abort")
		}
		if len(actions) > 0 && strings.HasPrefix(target, "file:") {
			p.ToolRules = append(p.ToolRules, AccessToolRule{Target: target, Tool: "file_transfer", Actions: actions})
		}
	}
	for target := range p.TargetIdentities {
		if !slices.ContainsFunc(p.ToolRules, func(rule AccessToolRule) bool { return rule.Target == target }) {
			delete(p.TargetIdentities, target)
		}
	}
	p.AllowedTargets = slices.DeleteFunc(p.AllowedTargets, func(target string) bool { return target != "hub" && p.TargetIdentities[target] == "" })
	if len(p.ToolRules) == 0 {
		return nil, errors.New("selected machines do not expose the requested tools")
	}
	p, err = normalizeAccessProfile(p)
	if err != nil {
		return nil, err
	}
	return &oauthOnboardingGrant{Profile: p}, nil
}

func oauthTransferRoots(raw string, selected bool) ([]string, error) {
	roots := []string{}
	if selected {
		for _, folder := range strings.Split(raw, "\n") {
			if folder = strings.TrimSpace(folder); folder != "" {
				if !path.IsAbs(folder) || path.Clean(folder) != folder || folder == "/" || strings.ContainsRune(folder, 0) {
					return nil, errors.New("file transfer requires canonical absolute folder paths below the filesystem root")
				}
				roots = append(roots, folder)
			}
		}
		if len(roots) == 0 {
			return nil, errors.New("specify at least one folder for each selected file transfer action")
		}
	}
	return roots, nil
}

func (s *Server) oauthReconnectPost(w http.ResponseWriter, r *http.Request, scope string, sessionConsent bool) (*oauthReconnectChoice, error) {
	form := r.PostForm
	action := form.Get("reconnect_action")
	if (action != "keep" && !sessionConsent) || !validJWTScopes(scope) || !s.oauthConsentSameOrigin(r) || r.URL.RawQuery != "" {
		return nil, errOAuthReconnectChanged
	}
	choice, valid := s.readOAuthReconnect(r)
	if !valid || choice.Action != action {
		return nil, errOAuthReconnectChanged
	}
	snapshot := s.snapshotOAuthConsent(form.Get("client_id"))
	if snapshot == nil {
		return nil, errOAuthReconnectChanged
	}
	client, profiles, agents := snapshot.client, snapshot.profiles, snapshot.agents
	if !oauthReconnectEligible(client, form) || choice.Before != oauthReconnectBefore(client, profiles) {
		return nil, errOAuthReconnectChanged
	}
	switch action {
	case "keep":
		if choice.Grant != nil {
			return nil, errOAuthReconnectChanged
		}
		return &choice, nil
	case oauthReconnectChange:
		id := form.Get("reconnect_profile")
		custom := form.Get("customize_access") == "on"
		transfer := form.Get("reconnect_transfer") == "on"
		// oauthReconnectDecision reads the choice the rights screen made.
		// A form without the radio (an older client) is read from its fields.
		mode, err := oauthReconnectDecision(form.Get("reconnect_choice"), id, custom, transfer)
		if err != nil {
			return nil, err
		}
		if mode == oauthReconnectKeep {
			return &choice, nil
		}
		// The ready-made full owner access is the first entry of the list.
		if mode == oauthReconnectProfile && id == oauthReconnectOwner {
			mode = oauthReconnectOwner
		}
		if mode == oauthReconnectOwner {
			if !sessionConsent {
				return nil, errors.New("full owner access needs the signed-in owner")
			}
			if form.Get("reconnect_fleet_ack") != "on" {
				return nil, errors.New("confirm that the fleet grant includes newly approved machines")
			}
			choice.Grant = &oauthOnboardingGrant{FullOwner: true}
			return &choice, nil
		}
		if mode == oauthReconnectProfile {
			p := profiles[id]
			if !oauthReconnectProfileAllowed(client, p, scope) && !sessionConsent {
				return nil, errors.New("approved profile is not available for this connection")
			}
			choice.Grant = &oauthOnboardingGrant{Profile: p}
			choice.Existing = true
		} else {
			if !oauthReconnectCanCustomize(client) && !sessionConsent {
				return nil, errors.New("this connection must keep its administrator-assigned profile")
			}
			var grant *oauthOnboardingGrant
			if transfer {
				grant, err = oauthTransferProfile(form, agents, scope)
			} else {
				grant, err = s.oauthOnboardingProfile(r, scope)
			}
			if err != nil {
				return nil, err
			}
			grant.Profile = cloneAccessProfile(grant.Profile)
			choice.Grant = grant
		}
		// One screen: the password was entered on the first screen and the
		// session proves it, so the confirmation below issues the code at once.
		if choice.Grant.Profile.ApprovedFleet && form.Get("reconnect_fleet_ack") != "on" && form.Get("future_machines_ack") != "on" {
			return nil, errors.New("confirm that the fleet grant includes newly approved machines")
		}
		if choice.Existing && oauthReconnectFingerprint(profiles[choice.Grant.Profile.ID]) != oauthReconnectFingerprint(choice.Grant.Profile) {
			return nil, errOAuthReconnectChanged
		}
		return &choice, nil
	default:
		return nil, errors.New("unknown reconnect choice")
	}
}

// The decisions of the rights screen for an existing connection.
const (
	oauthReconnectKeep    = "keep"
	oauthReconnectProfile = "profile"
	oauthReconnectCustom  = "custom"
	oauthReconnectChange  = "change"
	// oauthReconnectOwner is the ready-made "full owner access" entry.
	oauthReconnectOwner = "owner-full"
)

// oauthReconnectDecision is pure: the radio value wins when present; a form
// without it is read from the fields it carries. Exactly one source of new
// rights is accepted.
func oauthReconnectDecision(radio, profile string, custom, transfer bool) (string, error) {
	if radio != "" {
		switch radio {
		case oauthReconnectKeep:
			return oauthReconnectKeep, nil
		case oauthReconnectProfile:
			if profile == "" {
				return "", errors.New("choose one approved profile or custom permissions")
			}
			return oauthReconnectProfile, nil
		case oauthReconnectCustom:
			if !custom && !transfer {
				return "", errors.New("choose one approved profile or custom permissions")
			}
			return oauthReconnectCustom, nil
		case oauthReconnectOwner:
			return oauthReconnectOwner, nil
		}
		return "", errors.New("unknown reconnect choice")
	}
	switch {
	case profile == "" && !custom && !transfer:
		return oauthReconnectKeep, nil
	case profile != "" && (custom || transfer), custom && transfer:
		return "", errors.New("choose one approved profile or custom permissions")
	case profile != "":
		return oauthReconnectProfile, nil
	}
	return oauthReconnectCustom, nil
}

func (s *Server) useOAuthReconnectChoiceLocked(choice *oauthReconnectChoice) bool {
	if s.oauthReconnectUsed == nil {
		s.oauthReconnectUsed = make(map[string]int64)
	}
	now := s.now().Unix()
	for id, expires := range s.oauthReconnectUsed {
		if expires <= now {
			delete(s.oauthReconnectUsed, id)
		}
	}
	if len(s.oauthReconnectUsed) >= oauthClientsMaxItems || s.oauthReconnectUsed[choice.ID] != 0 || choice.Expires <= now {
		return false
	}
	s.oauthReconnectUsed[choice.ID] = choice.Expires
	return true
}

func reconnectTargetName(target string, agents map[string]Agent) string {
	if agent := agents[target]; agent.Name != "" {
		return agent.Name + " (" + target + ")"
	}
	return target
}

func oauthReconnectRequest(form url.Values) url.Values {
	request := url.Values{}
	for _, key := range []string{"response_type", "client_id", "redirect_uri", "state", "scope", "code_challenge", "code_challenge_method", "resource"} {
		if value := form.Get(key); value != "" {
			request.Set(key, value)
		}
	}
	return request
}

func (s *Server) completeOAuthReconnect(code oauthCode) (result error) {
	choice := code.Reconnect
	if choice.Expires <= s.now().Unix() || s.cfg.OAuthClientSecret == "" {
		return errOAuthReconnectChanged
	}
	grant := choice.Grant
	if grant == nil {
		return s.bindOAuthReconnect(code)
	}
	p := grant.Profile
	operation := map[string]any{"operation_id": newID(), "actor": "owner browser consent", "action": "oauth_reconnect", "target": code.ClientID, "profile_id": p.ID, "status": "started"}
	if err := s.appendAccessOperation(operation); err != nil {
		return errors.New("operation history unavailable; no change applied")
	}
	defer func() {
		operation = cloneMap(operation)
		operation["status"] = "completed"
		if result != nil {
			operation["status"] = "failed"
		}
		if err := s.appendAccessOperation(operation); err != nil && result == nil {
			result = errors.New("access change recorded but completion history unavailable; inspect before retry")
		}
	}()
	if !choice.Existing && !grant.FullOwner {
		if _, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.refreshOAuthClientsStateLocked(); err != nil {
				return err
			}
			if choice.Before != oauthReconnectBefore(s.oauthClients[code.ClientID], profiles) {
				return errOAuthReconnectChanged
			}
			if _, exists := profiles[p.ID]; exists {
				return errOAuthReconnectChanged
			}
			profiles[p.ID] = p
			return nil
		}); err != nil {
			return err
		}
	}
	return s.bindOAuthReconnect(code)
}

func (s *Server) bindOAuthReconnect(code oauthCode) error {
	choice := code.Reconnect
	// Same lock order as profile updates; retain the profile snapshot until
	// the OAuth client's compare-and-swap has committed.
	accessProfilesProcessMu.Lock()
	defer accessProfilesProcessMu.Unlock()
	var profiles map[string]AccessProfile
	if path := s.accessProfilesStatePath(); path != "" {
		lock, err := acquireAccessProfilesFileLock(path)
		if err != nil {
			return err
		}
		defer ReleaseUpdateLock(lock)
		profiles, err = s.readControlProfiles(path)
		if err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accessProfilesStatePath() == "" {
		profiles = s.accessProfiles
	}
	if err := s.refreshOAuthClientsStateLocked(); err != nil {
		return err
	}
	client := s.oauthClients[code.ClientID]
	if client.Revoked || client.FirstGrant || !slices.Contains(client.RedirectURIs, code.RedirectURI) ||
		choice.Before != oauthReconnectBefore(client, profiles) {
		return errOAuthReconnectChanged
	}
	grant := choice.Grant
	if grant == nil {
		return nil
	}
	if grant.FullOwner {
		client.Role, client.ProfileID, client.Delegate = "owner", "", nil
		client.Onboarded, client.ConsentProfileID, client.ConsentRevision = false, "", newID()
		s.oauthClients[code.ClientID] = client
		return s.saveOAuthClientsStateLocked()
	}
	p := grant.Profile
	if oauthReconnectFingerprint(profiles[p.ID]) != oauthReconnectFingerprint(p) {
		return errOAuthReconnectChanged
	}
	if grant.Delegate != nil && grant.Delegate.ProfileID != "" {
		delegated := profiles[grant.Delegate.ProfileID]
		if delegated.Version != grant.Delegate.ProfileVersion || !oauthDelegableProfile(delegated) {
			return errOAuthReconnectChanged
		}
	}
	client.ProfileID, client.Delegate, client.Onboarded = p.ID, grant.Delegate, true
	client.Role, client.ConsentRevision = "client", newID()
	if !choice.Existing {
		client.ConsentProfileID = p.ID
	} else if client.ConsentProfileID != p.ID {
		client.ConsentProfileID = ""
	}
	s.oauthClients[code.ClientID] = client
	if err := s.saveOAuthClientsStateLocked(); err != nil {
		return err
	}
	return nil
}
