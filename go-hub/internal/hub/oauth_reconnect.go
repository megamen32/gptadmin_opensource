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

func (s *Server) oauthReconnectPage(r *http.Request, form url.Values, scope string, snapshot *oauthConsentSnapshot) (controls, button string, edit bool) {
	if s.cfg.AdminPassword == "" || !validJWTScopes(scope) || snapshot == nil {
		return "", "", false
	}
	client, profiles, agents := snapshot.client, snapshot.profiles, snapshot.agents
	if !oauthReconnectEligible(client, form) {
		return "", "", false
	}
	editURL := "/oauth/authorize?" + oauthReconnectRequest(form).Encode() + "&gptadmin_edit=1"
	owner := s.authenticatedAdminCookie(r)
	if !owner {
		editURL = "/admin/login?" + url.Values{"next": {editURL}}.Encode()
	}
	choice := oauthReconnectChoice{ID: newID(), Before: oauthReconnectBefore(client, profiles), Expires: s.now().Add(5 * time.Minute).Unix()}
	if !owner {
		choice.Action = "keep"
		controls = reconnectHidden("reconnect_action", "keep") + reconnectHidden("reconnect_token", s.signOAuthReconnect(r, form, choice))
		return controls + `<p><a href="` + html.EscapeString(editURL) + `">Изменить доступ</a></p>`, "Оставить текущий доступ", false
	}
	// Один unified-блок прав, всегда прямо на странице подтверждения: любое
	// подключение (новое или существующее), любой профиль, настраиваемые
	// права — владелец решает на месте, без отдельного входа.
	choice.Action = "review"
	var options strings.Builder
	for _, id := range sortedOAuthKeys(profiles) {
		profile := profiles[id]
		if oauthReconnectProfileAllowed(client, profile, scope) || owner {
			fmt.Fprintf(&options, `<option value="%s">%s</option>`, html.EscapeString(id), html.EscapeString(profile.Name))
		}
	}
	controls = reconnectHidden("reconnect_action", "review") + reconnectHidden("reconnect_token", s.signOAuthReconnect(r, form, choice)) +
		`<h2>Изменить доступ</h2><p>Роль после изменения: обычный клиент. Текущие права действуют до подтверждения и обмена кода.</p>`
	if options.Len() != 0 {
		controls += `<label>Одобренный профиль (режим, инструменты, машины и папки) <select name="reconnect_profile"><option value="">Не выбран</option>` + options.String() + `</select></label>`
	}
	if oauthReconnectCanCustomize(client) {
		mode := accessModeReadonly
		if scopeCanExec(scope) {
			mode = accessModeFull
		}
		controls += s.renderOAuthOnboardingControls(r, form, mode, agents, profiles)
		controls += renderOAuthTransferControls(agents, mode == accessModeFull)
	}
	return controls, "Проверить права", true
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
	case "review":
		id := form.Get("reconnect_profile")
		custom := form.Get("customize_access") == "on"
		transfer := form.Get("reconnect_transfer") == "on"
		if (id == "" && !custom && !transfer) || (id != "" && (custom || transfer)) || (custom && transfer) || choice.Grant != nil {
			return nil, errors.New("choose one approved profile or custom permissions")
		}
		if custom || transfer {
			if !oauthReconnectCanCustomize(client) && !sessionConsent {
				return nil, errors.New("this connection must keep its administrator-assigned profile")
			}
			var grant *oauthOnboardingGrant
			var err error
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
		} else {
			p := profiles[id]
			if !oauthReconnectProfileAllowed(client, p, scope) && !sessionConsent {
				return nil, errors.New("approved profile is not available for this connection")
			}
			choice.Grant = &oauthOnboardingGrant{Profile: p}
			choice.Existing = true
		}
		choice.Action = "confirm"
		s.showOAuthReconnectReview(w, r, form, choice, agents)
		return nil, nil
	case "confirm":
		if choice.Grant == nil || !s.adminPasswordOK(form.Get("password")) {
			return nil, errors.New("confirm the reviewed access with the owner password")
		}
		p := choice.Grant.Profile
		if p.ApprovedFleet && form.Get("reconnect_fleet_ack") != "on" {
			return nil, errors.New("confirm that the fleet grant includes newly approved machines")
		}
		if choice.Existing && oauthReconnectFingerprint(profiles[p.ID]) != oauthReconnectFingerprint(p) {
			return nil, errOAuthReconnectChanged
		}
		return &choice, nil
	default:
		return nil, errors.New("unknown reconnect choice")
	}
}

func (s *Server) showOAuthReconnectReview(w http.ResponseWriter, r *http.Request, form url.Values, choice oauthReconnectChoice, agents map[string]Agent) {
	var fields strings.Builder
	for _, key := range []string{"client_id", "redirect_uri", "state", "scope", "code_challenge", "code_challenge_method", "resource", "consent"} {
		fields.WriteString(reconnectHidden(key, form.Get(key)))
	}
	fields.WriteString(reconnectHidden("reconnect_action", "confirm"))
	fields.WriteString(reconnectHidden("reconnect_token", s.signOAuthReconnect(r, form, choice)))
	grant := choice.Grant
	p := grant.Profile
	var review strings.Builder
	mode := "Полный в пределах перечисленных разрешений"
	if p.AccessMode == accessModeReadonly || p.ApprovalMode == approvalModeReadOnly {
		mode = "Только чтение"
	}
	fmt.Fprintf(&review, "Профиль: %s\nРоль: обычный клиент\nРежим: %s\nИнструменты: %s\n", p.Name, mode, strings.Join(p.AllowedTools, ", "))
	for _, target := range p.AllowedTargets {
		fmt.Fprintf(&review, "\nМашина: %s\n", reconnectTargetName(target, agents))
		if roots := p.TargetFolders[p.TargetIdentities[target]]; len(roots) != 0 {
			fmt.Fprintf(&review, "Папки: %s\n", strings.Join(roots, ", "))
		}
	}
	for _, rule := range p.ToolRules {
		fmt.Fprintf(&review, "%s · %s · действия: %s", reconnectTargetName(rule.Target, agents), rule.Tool, strings.Join(rule.Actions, ", "))
		if rule.ReadOnly {
			review.WriteString(" (только чтение)")
		}
		review.WriteByte('\n')
	}
	for _, entry := range []struct {
		label string
		roots *[]string
	}{{"Чтение", p.ReadRoots}, {"Запись", p.WriteRoots}} {
		if entry.roots != nil {
			fmt.Fprintf(&review, "%s: %s\n", entry.label, strings.Join(*entry.roots, ", "))
		}
	}
	if grant.Delegate != nil {
		review.WriteString("Управление другими обычными подключениями включено.\n")
		if grant.Delegate.ProfileID != "" {
			fmt.Fprintf(&review, "Одобренный профиль для выдачи: %s (редакция %d)\n", grant.Delegate.ProfileID, grant.Delegate.ProfileVersion)
		}
	}
	fleetWarning := ""
	if p.ApprovedFleet {
		fleetWarning = `<p><label><input type="checkbox" name="reconnect_fleet_ack" required> Весь флот, включая новые машины: доступ появится сразу после их одобрения без дополнительного подтверждения.</label></p>`
	}
	setOAuthConsentHeaders(w)
	_, _ = fmt.Fprint(w, `<!doctype html><html lang="ru"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Проверка прав GPTAdmin</title><main><h1>Проверьте новый доступ</h1><p>Подключение: `+html.EscapeString(form.Get("client_id"))+`</p><pre style="white-space: pre-wrap">`+html.EscapeString(review.String())+`</pre><p>Действуют правила сервера и исполнителей.</p><form method="POST" action="/oauth/authorize">`+fields.String()+fleetWarning+`<label>Пароль владельца <input type="password" name="password" autocomplete="current-password" required></label><button type="submit">Подтвердить изменение доступа</button></form><p><a href="/oauth/authorize?`+html.EscapeString(oauthReconnectRequest(form).Encode())+`">Вернуться к текущему доступу</a></p></main></html>`)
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
	if !choice.Existing {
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
