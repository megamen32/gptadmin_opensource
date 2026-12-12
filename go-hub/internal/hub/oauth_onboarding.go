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
	ProfileID      string `json:"profile_id,omitempty"`
	ProfileVersion int64  `json:"profile_version,omitempty"`
}

type oauthOnboardingGrant struct {
	Profile  AccessProfile
	Delegate *oauthDelegation
	// FullOwner is the owner's explicit "full access" choice for an existing
	// connection: no profile, the owner role, every machine. It is exactly
	// what a new registration has before any profile is bound.
	FullOwner bool `json:"full_owner,omitempty"`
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
	for _, key := range []string{"client_id", "redirect_uri", "state", "scope", "code_challenge", "code_challenge_method", "resource"} {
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
	return &oauthConsentSnapshot{s.oauthClients[clientID], cloneAccessProfiles(s.accessProfiles), targetAgentMap(s.publicAgentsLocked(nil))}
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
		if p.Version == client.Delegate.ProfileVersion && oauthDelegableProfile(p) {
			management += " Может применять одобренный владельцем профиль и выдавать новые подключения только для чтения в рамках этой редакции."
		}
	} else if mode == accessModeFull && (client.Role == "admin" || client.Role == "owner") && profileAllowsTool(policy, "access_clients") && profileAllowsTarget(policy, "hub") {
		management = "Сохраняет управление доступом, включая доступ к сохранённым учётным данным там, где это разрешено."
	}
	summary := effect + " " + management + "<br>" + where
	if s.cfg.AdminPassword == "" || !client.FirstGrant || !oauthProfileUntouched(client) || !oauthOnboardingPKCE(form) || !slices.Contains(client.RedirectURIs, form.Get("redirect_uri")) {
		return summary, ""
	}
	if !owner {
		loginQuery := url.Values{"next": {"/oauth/authorize?" + form.Encode()}}
		return summary, `<p><a href="/admin/login?` + html.EscapeString(loginQuery.Encode()) + `">Войти, чтобы выбрать права</a></p>`
	}
	return summary, s.renderOAuthOnboardingControls(r, form, mode, snapshot.agents, snapshot.profiles)
}

func (s *Server) renderOAuthOnboardingControls(r *http.Request, form url.Values, mode string, agents map[string]Agent, profiles map[string]AccessProfile) string {
	var machines, options strings.Builder
	for _, target := range sortedOAuthKeys(agents) {
		if identity := oauthMachineIdentity(target, agents); identity != "" {
			fmt.Fprintf(&machines, `<div class="machine" data-folder-capable="%t"><label><input type="checkbox" name="machine" value="%s"> %s</label><div class="machine-folders" hidden><label>Абсолютные пути к папкам, по одному на строку<textarea name="folders_%s" rows="3" disabled></textarea></label></div></div>`,
				intFromAny(agents[target].Meta["filesystem_acl_version"]) >= 1, identity, html.EscapeString(agents[target].Name), identity)
		}
	}
	if machines.Len() == 0 {
		machines.WriteString(`<p>Подтверждённых машин нет.</p>`)
	}
	for _, id := range sortedOAuthKeys(profiles) {
		if p := profiles[id]; oauthDelegableProfile(p) {
			fmt.Fprintf(&options, `<option value="%s:%d">%s</option>`, html.EscapeString(id), p.Version, html.EscapeString(p.Name))
		}
	}
	return fmt.Sprintf(oauthOnboardingControls, s.oauthOnboardingToken(r, form), mode == accessModeFull, machines.String(), options.String())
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
	record := s.oauthClients[r.Form.Get("client_id")]
	s.mu.Unlock()
	if record.Revoked {
		return false, nil, errors.New("connection has been revoked")
	}
	if !custom {
		return record.FirstGrant, nil, nil
	}
	if !record.FirstGrant || !oauthProfileUntouched(record) || !slices.Contains(record.RedirectURIs, r.PostForm.Get("redirect_uri")) {
		return false, nil, errors.New(denied)
	}
	grant, err := s.oauthOnboardingProfile(r, scope)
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
			if err != nil || strconv.FormatInt(p.Version, 10) != version || !oauthDelegableProfile(p) {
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
		if _, err := s.updateAccessProfiles(func(profiles map[string]AccessProfile) error {
			if _, exists := profiles[grant.Profile.ID]; exists {
				return errors.New("connection profile already exists")
			}
			profiles[grant.Profile.ID] = grant.Profile
			return nil
		}); err != nil {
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

const oauthOnboardingControls = `<input type="hidden" name="onboarding_token" value="%s">
<details><summary>Что может это подключение</summary>
<label><input id="customize" type="checkbox" name="customize_access"> Использовать эти права для этого подключения</label>
<fieldset id="connection-permissions" data-write-scope="%t" disabled>
<label><input id="run-commands" type="checkbox" name="run_commands"> Запускать команды</label>
<p>Команды выполняются от имени исполнителя и могут читать и изменять файлы. Для запуска команд выберите «Чтение и изменение» и «Все доступные файлы»; ограничить команды отдельными папками нельзя.</p>
<p id="read-scope-note" hidden>Приложение запросило только чтение. Команды и изменение файлов недоступны; управлять другими подключениями можно только через API доступа GPTAdmin.</p>
<fieldset><legend>Доступ к файлам</legend>
<label>Действия с файлами <select id="file-access" name="file_access"><option value="none">Нет</option><option value="read">Чтение</option><option value="edit">Чтение и изменение</option></select></label>
<label>Файлы <select id="file-scope" name="file_scope"><option value="folders">Выбранные папки на каждой машине</option><option value="all">Все доступные файлы</option></select></label>
<fieldset><legend>На каких машинах</legend>
<label><input id="selected-machines" type="radio" name="machine_scope" value="selected" checked> Выбранные машины</label>
<div id="machine-picker">%s</div>
<label><input id="fleet" type="radio" name="machine_scope" value="fleet" disabled> Весь флот, включая новые машины</label>
<p>Весь флот доступен только с вариантом «Все доступные файлы».</p>
<div id="future-machines-warning" hidden><label><input id="future-machines-ack" type="checkbox" name="future_machines_ack" disabled> Я понимаю, что подключение получит доступ ко всем доступным файлам и на новых машинах сразу после их одобрения, без дополнительного подтверждения.</label></div>
</fieldset></fieldset>
<label><input id="manage" type="checkbox" name="manage_connections"> Управлять другими подключениями и их правами</label>
<p>Позволяет видеть и отзывать другие обычные подключения. С одобренным профилем — применять его и выдавать новые подключения только для чтения. Подключение не может менять свои права, действовать от имени привилегированных подключений, читать сохранённые учётные данные или менять настройки хаба.</p>
<label>Профиль, который это подключение может применять или выдавать <select id="delegated-profile" name="delegated_profile"><option value="">Нет — только просмотр и отзыв</option>%s</select></label>
</fieldset></details>
<script>
document.addEventListener('DOMContentLoaded', () => {
 const field = id => document.getElementById(id);
 const effect = field('access-effect'), original = effect.innerHTML;
 const customize = field('customize'), commands = field('run-commands'), files = field('file-access');
 const scope = field('file-scope'), fleet = field('fleet'), selected = field('selected-machines'), manage = field('manage');
 const acknowledgement = field('future-machines-ack');
 const writable = field('connection-permissions').dataset.writeScope === 'true';
 commands.disabled = !writable;
 files.querySelector('[value="edit"]').disabled = !writable;
 field('read-scope-note').hidden = writable;
 const update = () => {
   field('connection-permissions').disabled = !customize.checked;
   fleet.disabled = scope.value !== 'all' || files.value === 'none';
   if (fleet.disabled && fleet.checked) selected.checked = true;
   field('machine-picker').hidden = fleet.checked;
   field('future-machines-warning').hidden = !fleet.checked;
   acknowledgement.disabled = !fleet.checked;
   acknowledgement.required = fleet.checked;
   if (!fleet.checked) acknowledgement.checked = false;
   for (const machine of field('machine-picker').querySelectorAll('.machine')) {
     const pick = machine.querySelector('[name="machine"]');
     const folders = machine.querySelector('.machine-folders');
     const input = folders.querySelector('textarea');
     pick.disabled = fleet.checked || files.value === 'none' || (scope.value === 'folders' && machine.dataset.folderCapable !== 'true');
     if (pick.disabled) pick.checked = false;
     folders.hidden = !pick.checked || scope.value !== 'folders';
     input.disabled = folders.hidden;
     input.required = !folders.hidden;
   }
   field('delegated-profile').disabled = !manage.checked;
   const invalid = commands.checked && (files.value !== 'edit' || scope.value !== 'all');
   commands.setCustomValidity(invalid ? 'Для запуска команд нужны «Чтение и изменение» и «Все доступные файлы».' : '');
   if (!customize.checked) { effect.innerHTML = original; return; }
   const fileEffect = {none: 'Без прямого доступа к файлам.', read: 'Может читать разрешённые файлы.', edit: 'Может читать и изменять разрешённые файлы.'};
   const location = files.value === 'none' ? '' : fleet.checked ? ' На всех подтверждённых машинах, включая новые.' : ' Только на выбранных подтверждённых машинах.';
   const folderEffect = files.value !== 'none' && scope.value === 'folders' ? ' Только в выбранных папках.' : '';
   const management = manage.checked ? ' Может видеть и отзывать другие обычные подключения.' + (field('delegated-profile').value ? ' Может применять выбранный профиль и выдавать новые подключения только для чтения в рамках этой редакции.' : '') : ' Не может управлять доступом.';
   effect.textContent = (commands.checked && !invalid ? 'Может запускать команды. ' : 'Не может запускать команды. ') + fileEffect[files.value] + location + folderEffect + management + ' Действуют правила сервера и машин.';
 };
 document.querySelector('form').addEventListener('change', update);
 update();
});
</script>`
