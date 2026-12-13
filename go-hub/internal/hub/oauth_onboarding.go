package hub

import (
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

type oauthDelegation struct {
	OwnerConsent   string `json:"owner_consent,omitempty"`
	ProfileID      string `json:"profile_id,omitempty"`
	ProfileVersion int64  `json:"profile_version,omitempty"`
}

type oauthOnboardingGrant struct {
	Existing bool `json:"existing,omitempty"`
	Profile  AccessProfile
	Delegate *oauthDelegation
	// FullOwner is the owner's explicit "full access" choice for an existing
	// connection: no profile, the owner role, every machine. It is exactly
	// what a new registration has before any profile is bound.
	FullOwner bool `json:"full_owner,omitempty"`
	// Replace: the owner chose to change an existing profile instead of
	// creating a new one; every connection with that profile gets the change.
	Replace *oauthProfileReplacement `json:"replace,omitempty"`
}

func copyOAuthForm(form url.Values) url.Values {
	copy := make(url.Values, len(form))
	for key, values := range form {
		copy[key] = slices.Clone(values)
	}
	return copy
}

func oauthProfileUntouched(record oauthClientMetadata) bool {
	return record.ProfileID == "" && record.Delegate == nil && (record.Role == "" || record.Role == "client")
}

func (s *Server) oauthOnboardingToken(r *http.Request, form url.Values) string {
	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil {
		return ""
	}
	bound := []string{cookie.Value}
	for _, key := range oauthRequestKeys {
		if key == "connection_alias" {
			continue
		}
		bound = append(bound, form.Get(key))
	}
	payload, _ := json.Marshal(bound)
	return base64.RawURLEncoding.EncodeToString(s.adminSessionMAC("oauth-onboarding\x00" + string(payload)))
}

type oauthConsentSnapshot struct {
	client   oauthClientMetadata
	profiles map[string]AccessProfile
	agents   map[string]Agent
}

func (s *Server) snapshotOAuthConsent(clientID string) *oauthConsentSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshAccessStateLocked() != nil {
		return nil
	}
	client, ok := s.oauthClients[clientID]
	if !ok {
		return nil
	}
	return &oauthConsentSnapshot{client, cloneAccessProfiles(s.accessProfiles), targetAgentMap(s.publicAgentsLocked(nil))}
}

func (s *Server) oauthConsentAccess(r *http.Request, form url.Values, scope string, snapshot *oauthConsentSnapshot) (string, string) {
	if snapshot == nil {
		return "Назначенный доступ не удалось проверить.", ""
	}
	client := snapshot.client
	profile, bound := snapshot.profiles[client.ProfileID]
	owner := s.authenticatedAdminCookie(r)
	if client.Revoked {
		return "Подключение отозвано.", ""
	}
	if !owner && (client.ProfileID != "" || client.Delegate != nil || !ordinaryConnectionRole(client.Role)) {
		return "Подключение сохраняет назначенные права. Войдите, чтобы увидеть их. Действуют правила сервера и машин.", ""
	}
	policy := requestWithAuthClaims(r, map[string]any{"scope": scope})
	where := "Профиль не назначен. Действуют правила сервера и машин."
	if bound {
		policy = requestWithAccessProfile(policy, profile)
		where = "Где действует: " + html.EscapeString(profile.Name) + ". Машины, инструменты и файловые правила профиля продолжают действовать."
	} else if client.ProfileID != "" {
		return "Назначенный профиль доступа не удалось проверить.", ""
	}
	mode := requestAccessMode(policy)
	effect := "Может запускать команды и изменять разрешённые файлы."
	if client.Onboarded && bound {
		commandEffect := "Не может запускать команды."
		if mode == accessModeFull && containsString(profile.AllowedTools, "shell_exec") && !filesystemACLActive(profile) {
			commandEffect = "Может запускать команды."
		}
		fileEffect := "Без прямого доступа к файлам."
		if containsString(profile.AllowedTools, "file_editor") {
			fileEffect = "Может читать разрешённые файлы."
			if mode == accessModeFull && (profile.WriteRoots != nil || (!filesystemACLActive(profile) && len(profile.ToolRules) == 0)) {
				fileEffect = "Может читать и изменять разрешённые файлы."
			}
		}
		effect = commandEffect + " " + fileEffect
	} else if mode == accessModeReadonly {
		effect = "Может читать разрешённые данные. Не может запускать команды или изменять файлы."
	} else if bound {
		effect = "Может использовать только команды и действия с файлами из назначенного профиля."
	}
	management := "Не может управлять доступом."
	if client.Delegate != nil {
		management = "Может видеть и отзывать другие обычные подключения."
		p := snapshot.profiles[client.Delegate.ProfileID]
		if client.Delegate.allowsOwner(p) {
			management += " " + oauthOwnerDelegationSummary
		} else if p.Version == client.Delegate.ProfileVersion && oauthOwnerDelegableProfile(p) {
			management += " Может применять одобренный владельцем профиль и выдавать новые подключения в рамках этой редакции."
		}
	} else if mode == accessModeFull && (client.Role == "admin" || client.Role == "owner") && profileAllowsTool(policy, "access_clients") && profileAllowsTarget(policy, "hub") {
		management = "Сохраняет управление доступом, включая доступ к сохранённым учётным данным там, где это разрешено."
	}
	summary := effect + " " + management + "<br>" + where
	if s.cfg.AdminPassword == "" || !oauthOnboardingPKCE(form) || !slices.Contains(client.RedirectURIs, form.Get("redirect_uri")) {
		return summary, ""
	}
	if !owner {
		loginQuery := url.Values{"next": {"/oauth/authorize?" + form.Encode()}}
		return summary, `<p><a href="/admin/login?` + html.EscapeString(loginQuery.Encode()) + `">Войти, чтобы выбрать права</a></p>`
	}
	// Without the write scope the screen offers reading only; the summary
	// keeps the wording of the scopes the application asked for.
	_ = mode
	var options, descriptions strings.Builder
	options.WriteString(`<option value="">— выберите —</option>`)
	if scopeCanExec(scope) {
		fmt.Fprintf(&options, `<option value="%s" data-fleet="true">Полный доступ владельца</option>`, oauthReconnectOwner)
		descriptions.WriteString(`<div class="first-profile-desc" data-profile="` + oauthReconnectOwner + `" hidden>` + oauthCurrentRights(oauthClientMetadata{Role: "owner"}, nil, snapshot.agents) + `</div>`)
	}
	for _, id := range sortedOAuthKeys(snapshot.profiles) {
		p := snapshot.profiles[id]
		if p.Version > 0 && (p.AccessMode != accessModeFull || scopeCanExec(scope)) {
			fmt.Fprintf(&options, `<option value="%s" data-fleet="%t">%s</option>`, html.EscapeString(id), p.ApprovedFleet, html.EscapeString(p.Name))
			descriptions.WriteString(`<div class="first-profile-desc" data-profile="` + html.EscapeString(id) + `" hidden>` + oauthCurrentRights(oauthClientMetadata{Role: "client", ProfileID: id, Onboarded: true}, snapshot.profiles, snapshot.agents) + `</div>`)
		}
	}
	return summary, `<h2>Что сделать</h2><fieldset><label class="choice"><input type="radio" name="first_choice" value="default" checked> Оставить как есть</label><label class="choice"><input type="radio" name="first_choice" value="profile"> Взять готовый профиль ` + oauthProfileHint(scope) + `</label><div class="sub" id="first-profile" hidden><label>Профиль <select class="profile-select" name="existing_profile" disabled>` + options.String() + `</select></label>` + descriptions.String() +
		`<label id="existing-fleet" hidden><input type="checkbox" name="existing_fleet_ack" disabled> Подтверждаю доступ к новым одобренным машинам флота</label></div><label class="choice"><input type="radio" name="first_choice" value="custom"> Настроить вручную</label><input type="checkbox" name="customize_access" id="customize" hidden><div class="sub" id="rights-wrap" hidden>` +
		s.renderOAuthRightsTree(r, form, scope, snapshot.agents, snapshot.profiles) + `</div></fieldset>
<script>
document.addEventListener('DOMContentLoaded', () => {
 const box = document.getElementById('customize'), wrap = document.getElementById('rights-wrap');
 if (!box || !wrap) return;
 const block = document.getElementById('first-profile'), profile = block.querySelector('[name=existing_profile]'), fleet = document.getElementById('existing-fleet');
 const ack = fleet.querySelector('input');
 const show = () => {
   const mode = document.querySelector('[name=first_choice]:checked').value;
   box.checked = mode !== 'default';
   wrap.hidden = mode !== 'custom'; block.hidden = mode !== 'profile'; profile.disabled = block.hidden; profile.required = !block.hidden;
   for (const item of block.querySelectorAll('.first-profile-desc')) item.hidden = item.dataset.profile !== profile.value;
   fleet.hidden = block.hidden || profile.selectedOptions[0].dataset.fleet !== 'true';
   if (fleet.hidden) ack.checked = false;
   ack.disabled = fleet.hidden;
   ack.required = !fleet.hidden;
   const effect = document.getElementById('access-effect'); if (effect) effect.hidden = mode !== 'default';
   const bottom = document.getElementById('rights-effect');
   if (!bottom) return;
   if (mode === 'default') bottom.textContent = 'Итог: ' + (effect ? effect.textContent.trim() : 'текущие права нового подключения');
   if (mode === 'profile') { const desc = block.querySelector('.first-profile-desc:not([hidden])'); bottom.textContent = 'Итог: ' + (desc ? desc.textContent.trim() : 'выберите профиль'); }
   document.getElementById('rights-tree').dispatchEvent(new Event('input'));
 };
 document.querySelector('form').addEventListener('change', show);
 show();
});
</script>`
}

func sortedOAuthKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func oauthMachineIdentity(target string, agents map[string]Agent) string {
	if !strings.HasPrefix(target, "shell:") || agents[target].Status == "awaiting_approval" || agents[target].Status == "disabled" {
		return ""
	}
	return approvedTargetIdentity(target, agents)
}

func oauthOnboardingPKCE(form url.Values) bool {
	challenge := form.Get("code_challenge")
	raw, err := base64.RawURLEncoding.DecodeString(challenge)
	return form.Get("code_challenge_method") == "S256" && err == nil && len(raw) == 32 && base64.RawURLEncoding.EncodeToString(raw) == challenge
}

func (s *Server) oauthOnboardingConsent(r *http.Request, sessionConsent bool, scope string) (bool, *oauthOnboardingGrant, error) {
	custom := r.PostForm.Get("customize_access") == "on"
	const denied = "connection access can only be chosen by the signed-in owner for this exact new registration"
	if custom {
		csrf := s.oauthOnboardingToken(r, r.PostForm)
		if !sessionConsent || csrf == "" || !hmac.Equal([]byte(csrf), []byte(r.PostForm.Get("onboarding_token"))) || !s.oauthConsentSameOrigin(r) || !oauthOnboardingPKCE(r.PostForm) || r.URL.RawQuery != "" {
			return false, nil, errors.New(denied)
		}
	}
	s.mu.Lock()
	if err := s.refreshOAuthClientsStateLocked(); err != nil {
		s.mu.Unlock()
		return false, nil, errors.New("OAuth registration state is unavailable")
	}
	record, exists := s.oauthClients[r.Form.Get("client_id")]
	s.mu.Unlock()
	if !exists || record.Revoked {
		return false, nil, errors.New("connection has been revoked")
	}
	if !custom {
		return record.FirstGrant, nil, nil
	}
	if !slices.Contains(record.RedirectURIs, r.PostForm.Get("redirect_uri")) {
		return false, nil, errors.New(denied)
	}
	var grant *oauthOnboardingGrant
	var err error
	if id := r.PostForm.Get("existing_profile"); id != "" {
		if id == oauthReconnectOwner {
			if r.PostForm.Get("connection_id") != "" || !scopeCanExec(scope) || r.PostForm.Get("existing_fleet_ack") != "on" {
				return false, nil, errors.New("confirm full owner access to the fleet")
			}
			return true, &oauthOnboardingGrant{FullOwner: true}, nil
		}
		s.mu.Lock()
		p, ok := s.accessProfiles[id]
		s.mu.Unlock()
		if !ok || p.Version < 1 || (p.AccessMode == accessModeFull && !scopeCanExec(scope)) {
			return false, nil, errors.New("selected profile is unavailable")
		}
		if p.ApprovedFleet && r.PostForm.Get("existing_fleet_ack") != "on" {
			return false, nil, errors.New("confirm that the fleet grant includes newly approved machines")
		}
		grant = &oauthOnboardingGrant{Profile: p, Existing: true}
	} else if r.PostForm.Get("first_choice") == "profile" {
		return false, nil, errors.New("choose an approved profile")
	} else if r.PostForm.Has("rights_files") {
		grant, err = s.oauthTreeGrant(r.PostForm, scope)
	} else {
		grant, err = s.oauthOnboardingProfile(r, scope)
	}
	return true, grant, err
}

func (s *Server) oauthConsentSameOrigin(r *http.Request) bool {
	origin := s.cfg.PublicOrigin
	if origin == "" && (r.TLS != nil || localOAuthBrowserHost(r.Host)) {
		scheme := "http://"
		if r.TLS != nil {
			scheme = "https://"
		}
		origin = scheme + r.Host
	}
	return origin != "" && r.Header.Get("Origin") == origin
}

func localOAuthBrowserHost(host string) bool {
	u, err := url.Parse("http://" + host)
	return err == nil && u.Host == host && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
}

func (s *Server) oauthOnboardingProfile(r *http.Request, scope string) (*oauthOnboardingGrant, error) {
	form := r.PostForm
	files, machines, paths := form.Get("file_access"), form.Get("machine_scope"), form.Get("file_scope")
	commands, manage := form.Get("run_commands") == "on", form.Get("manage_connections") == "on"
	if files != "none" && files != "read" && files != "edit" {
		return nil, errors.New("choose a file access level")
	}
	if commands && (files != "edit" || paths != "all") {
		return nil, errors.New("unrestricted commands can read and edit files; select Read + edit and Все доступные файлы to enable commands")
	}
	if (commands || files == "edit") && requestAccessMode(requestWithAuthClaims(r, map[string]any{"scope": scope})) != accessModeFull {
		return nil, errors.New("this OAuth request does not permit commands or file editing")
	}
	if files != "none" && ((paths != "folders" && paths != "all") || (machines != "selected" && machines != "fleet")) {
		return nil, errors.New("choose where file access applies")
	}
	if machines == "fleet" && (files == "none" || paths != "all") {
		return nil, errors.New("the entire fleet is only available with Все доступные файлы; folder grants require selected machines")
	}
	if machines == "fleet" && form.Get("future_machines_ack") != "on" {
		return nil, errors.New("confirm that the fleet grant also applies to newly approved machines")
	}
	profile := AccessProfile{
		ID: "oauth-" + newID(), Name: "OAuth connection permissions", Version: 1, UpdatedAt: time.Now().UTC(),
		AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted,
		AllowedTargets: []string{"hub"}, AllowedTools: []string{"ro", "discover", "schema", "job"},
		TargetIdentities: map[string]string{}, ApprovedFleet: machines == "fleet",
	}
	if files == "none" || files == "read" {
		profile.AccessMode = accessModeReadonly
	} else {
		profile.AllowedTools = append(profile.AllowedTools, "exec")
	}
	if files != "none" {
		profile.AllowedTools = append(profile.AllowedTools, "file_editor", "file_transfer", "system_inspect")
		if !profile.ApprovedFleet {
			s.mu.Lock()
			agents := targetAgentMap(s.publicAgentsLocked(nil))
			s.mu.Unlock()
			if err := pinOAuthMachines(&profile, agents, form, paths == "folders"); err != nil {
				return nil, err
			}
		}
		if paths == "folders" {
			profile.ReadRoots = &[]string{}
			if files == "edit" {
				profile.WriteRoots = &[]string{}
			}
		}
	}
	if commands {
		profile.AllowedTools = append(profile.AllowedTools, "shell_exec")
	}
	var delegate *oauthDelegation
	if manage {
		delegate = &oauthDelegation{}
		if picked := form.Get("delegated_profile"); picked != "" {
			separator := strings.LastIndexByte(picked, ':')
			if separator < 1 {
				return nil, errors.New("choose an existing bounded profile that can be delegated")
			}
			id, version := picked[:separator], picked[separator+1:]
			profiles, err := s.accessProfilesSnapshot()
			p := profiles[id]
			if err != nil || strconv.FormatInt(p.Version, 10) != version || !oauthOwnerDelegableProfile(p) {
				return nil, errors.New("choose an existing bounded profile that can be delegated")
			}
			delegate.ProfileID, delegate.ProfileVersion = id, p.Version
		}
		profile.AllowedTools = append(profile.AllowedTools, "access_clients")
		if profile.AccessMode == accessModeReadonly && requestAccessMode(requestWithAuthClaims(r, map[string]any{"scope": scope})) == accessModeFull {
			// Use the normal exec facade for management, without granting shell
			// tools or turning a read grant into an edit grant.
			profile.AccessMode = accessModeFull
			profile.AllowedTools = append(profile.AllowedTools, "exec")
			if files == "read" && paths == "all" {
				profile.ToolRules = []AccessToolRule{
					{Target: "hub", Tool: "access_clients"},
					{Target: "*", Tool: "file_editor", Actions: []string{"view"}},
					{Target: "*", Tool: "file_transfer", Actions: []string{"download_begin", "download_chunk", "download_abort", "stat", "list"}},
					{Target: "*", Tool: "system_inspect", Actions: []string{"read_file", "list_directory"}},
				}
			}
		}
	}
	profile, err := normalizeAccessProfile(profile)
	if err != nil {
		return nil, err
	}
	return &oauthOnboardingGrant{Profile: profile, Delegate: delegate}, nil
}

func pinOAuthMachines(profile *AccessProfile, agents map[string]Agent, form url.Values, scoped bool) error {
	selected := form["machine"]
	if len(selected) == 0 || len(selected) > accessProfileMaxListItems {
		return errors.New("select at least one verified machine")
	}
	if scoped {
		profile.TargetFolders = make(map[string][]string)
	}
	for _, identity := range selected {
		target := ""
		for id, agent := range agents {
			if identity == "" || oauthMachineIdentity(id, agents) != identity || (scoped && intFromAny(agent.Meta["filesystem_acl_version"]) < 1) {
				continue
			}
			if target != "" {
				return errors.New("the selected machine identity is ambiguous")
			}
			target = id
		}
		if target == "" {
			return errors.New("a selected machine is no longer verified or does not support selected-folder access")
		}
		var roots []string
		if scoped {
			for _, folder := range strings.Split(form.Get("folders_"+identity), "\n") {
				folder = strings.TrimSpace(folder)
				if folder == "" {
					continue
				}
				if !path.IsAbs(folder) || path.Clean(folder) != folder || strings.ContainsRune(folder, 0) {
					return errors.New("selected folders require canonical absolute paths, for example /srv/project")
				}
				roots = append(roots, folder)
			}
			if len(roots) == 0 {
				return errors.New("enter at least one absolute folder path for every selected machine")
			}
		}
		for _, id := range []string{target, "file:" + strings.TrimPrefix(target, "shell:")} {
			if _, ok := agents[id]; ok && profile.TargetIdentities[id] == "" {
				profile.AllowedTargets = append(profile.AllowedTargets, id)
				profile.TargetIdentities[id] = approvedTargetIdentity(id, agents)
				if scoped {
					profile.TargetFolders[profile.TargetIdentities[id]] = roots
				}
			}
		}
	}
	return nil
}

func (s *Server) completeOAuthOnboarding(code oauthCode) (result error) {
	if code.ConnectionID != "" && code.ConnectionID != code.ClientID {
		return s.completeOAuthConnection(code)
	}
	s.mu.Lock()
	err := s.refreshOAuthClientsStateLocked()
	record := s.oauthClients[code.ClientID]
	s.mu.Unlock()
	if err != nil || record.Revoked || (code.FirstGrant && !record.FirstGrant) || (!code.FirstGrant && record.FirstGrant) {
		return errors.New("registration changed; restart authorization")
	}
	if !record.FirstGrant {
		return nil
	}
	grant := code.Onboarding
	if grant != nil {
		if !oauthProfileUntouched(record) || !slices.Contains(record.RedirectURIs, code.RedirectURI) {
			return errors.New("registration permissions changed; restart authorization")
		}
		if s.cfg.OAuthClientSecret == "" {
			return errors.New("token signing unavailable")
		}
		operation := map[string]any{"operation_id": grant.Profile.ID, "actor": "owner browser consent", "action": "oauth_onboarding", "target": code.ClientID, "profile_id": grant.Profile.ID, "delegated_management": grant.Delegate != nil, "status": "started"}
		if err := s.appendAccessOperation(operation); err != nil {
			return errors.New("operation history unavailable")
		}
		defer func() {
			operation = cloneMap(operation)
			operation["status"] = "completed"
			if result != nil {
				operation["status"] = "failed"
			}
			if err := s.appendAccessOperation(operation); err != nil && result == nil {
				result = errors.New("connection approval recorded but completion history is unavailable; inspect before retry")
			}
		}()
		if err := storeOAuthGrantProfile(s, grant); err != nil {
			return errors.New("connection profile could not be saved")
		}
	}
	s.mu.Lock()
	if err := s.refreshOAuthClientsStateLocked(); err != nil {
		s.mu.Unlock()
		return errors.New("OAuth registration state is unavailable")
	}
	record = s.oauthClients[code.ClientID]
	if !record.FirstGrant || record.Revoked || (grant != nil && !oauthProfileUntouched(record)) {
		s.mu.Unlock()
		return errors.New("registration changed; restart authorization")
	}
	record.FirstGrant = false
	if grant != nil {
		record.ProfileID, record.Delegate, record.Onboarded = grant.Profile.ID, grant.Delegate, true
		record.ConsentProfileID = grant.Profile.ID
	}
	s.oauthClients[code.ClientID] = record
	err = s.saveOAuthClientsStateLocked()
	s.mu.Unlock()
	if err != nil {
		return errors.New("connection approval could not be saved")
	}
	return nil
}
