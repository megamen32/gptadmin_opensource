package hub

import (
	"crypto/hmac"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// oauthLoginStep marks the POST of the first consent screen. The owner asked
// for one order on every connect and reconnect: password, then the rights
// screen, then the redirect. The marker keeps that POST apart from a full
// authorization POST carrying the same fields.
const oauthLoginStep = "login"

// oauthRequestKeys are the authorize parameters carried from screen to screen.
var oauthRequestKeys = []string{"client_id", "connection_id", "connection_alias", "redirect_uri", "state", "scope", "code_challenge", "code_challenge_method", "resource"}

// adminCredentialOK is the single owner-credential check of the admin login
// and the first consent screen: the administrator password plus the MFA code
// when the security settings require one.
func (s *Server) adminCredentialOK(r *http.Request, password, mfaCode string) bool {
	return s.cfg.AdminPassword != "" && hmac.Equal([]byte(password), []byte(s.cfg.AdminPassword)) &&
		(!s.securityRequiresMFA() || s.verifyAdminMFARequest(r, mfaCode))
}

// startAdminSession signs the administrator session cookie for the browser
// that just proved the owner credential.
func (s *Server) startAdminSession(w http.ResponseWriter, r *http.Request) {
	expires := time.Now().Add(adminSessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    s.signAdminSession(expires),
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(adminSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   isSecureRequest(r) || strings.HasPrefix(s.origin(r), "https://"),
		SameSite: http.SameSiteLaxMode,
	})
}

// oauthAuthorizeLogin handles the password screen: a correct owner credential
// starts the administrator session and returns the browser to the same
// authorize request, which now renders the rights screen.
func (s *Server) oauthAuthorizeLogin(w http.ResponseWriter, r *http.Request) {
	if !s.oauthConsentSameOrigin(r) {
		writeOAuthJSON(w, oauthDiagnosticAuthorize, http.StatusForbidden, map[string]any{"error": "access_denied", "error_description": "request origin is not allowed"})
		return
	}
	if !s.adminCredentialOK(r, r.PostForm.Get("password"), r.PostForm.Get("mfa_code")) {
		s.authAudit("admin_login_denied", r, map[string]any{"reason": "bad_password", "screen": "oauth_authorize"})
		if s.authFailureRateLimited(w, r) {
			return
		}
		s.renderOAuthPasswordPage(w, r, r.PostForm, "Неверный пароль.")
		return
	}
	s.startAdminSession(w, r)
	s.authAudit("admin_login_ok", r, map[string]any{"auth_kind": "admin_password", "screen": "oauth_authorize"})
	back := url.Values{}
	for _, key := range oauthRequestKeys {
		if value := r.PostForm.Get(key); value != "" {
			back.Set(key, value)
		}
	}
	http.Redirect(w, r, "/oauth/authorize?"+back.Encode(), http.StatusSeeOther)
}

func (s *Server) renderOAuthPasswordPage(w http.ResponseWriter, r *http.Request, form url.Values, errMsg string) {
	var hidden strings.Builder
	for _, key := range oauthRequestKeys {
		hidden.WriteString(reconnectHidden(key, form.Get(key)))
	}
	hidden.WriteString(reconnectHidden("oauth_step", oauthLoginStep))
	mfa := ""
	if s.securityRequiresMFA() {
		mfa = `<label>MFA-код <input type="text" name="mfa_code" inputmode="numeric" autocomplete="one-time-code"></label>`
	}
	errorNote := ""
	if errMsg != "" {
		errorNote = `<p class="error" role="alert">` + html.EscapeString(errMsg) + `</p>`
	}
	setOAuthConsentHeaders(w)
	if errMsg != "" {
		w.WriteHeader(http.StatusUnauthorized)
	}
	_, _ = fmt.Fprint(w, `<!doctype html><html lang="ru"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Вход в BezHands</title><style>body{font-family:system-ui,sans-serif;background:#070a12;color:#e5eefc;display:grid;place-items:center;min-height:100vh;margin:0}.card{max-width:560px;padding:28px;border:1px solid #1e293b;border-radius:24px;background:#0f1623}input,button{width:100%;box-sizing:border-box;padding:14px;border-radius:14px;margin-top:10px}input{background:#111827;color:#fff;border:1px solid #334155}button{border:0;background:linear-gradient(135deg,#7c3aed,#06b6d4);color:#fff;font-weight:800}.muted{color:#94a3b8;overflow-wrap:anywhere}.error{color:#fca5a5}</style></head><body><main class="card"><h1>Вход в BezHands</h1><p class="muted">Подключение: `+html.EscapeString(form.Get("client_id"))+`</p><p class="muted">Введите пароль владельца. Следующим шагом откроется экран прав подключения.</p>`+errorNote+`<form method="POST" action="/oauth/authorize">`+hidden.String()+`<label>Пароль владельца <input type="password" name="password" autofocus required autocomplete="current-password"></label>`+mfa+`<button type="submit">Продолжить</button></form></main>`+oauthSubmitOnce+`</body></html>`)
}

// oauthDenialText is the Russian line the rights screen shows for a refused
// confirmation. The technical reason stays available to the audit log and
// the JSON answer of non-browser clients.
func oauthDenialText(err error) string {
	const restart = "Подключение или его права изменились, пока была открыта страница. Начните подключение заново."
	for text, russian := range map[string]string{
		"choose one approved profile or custom permissions":                                                            "Выберите профиль или настройте права вручную — что-то одно.",
		"this connection must keep its administrator-assigned profile":                                                 "Этому подключению назначен профиль администратором: выберите его или оставьте текущие права.",
		"approved profile is not available for this connection":                                                        "Этот профиль недоступен для данного подключения.",
		"confirm that the fleet grant includes newly approved machines":                                                "Этот профиль даёт доступ ко всему флоту, включая новые машины. Подтвердите флажком ниже.",
		"confirm that the fleet grant also applies to newly approved machines":                                         "Доступ ко всему флоту включает новые машины. Подтвердите это флажком.",
		"connection has been revoked":                                                                                  "Подключение отозвано.",
		"unrestricted commands can read and edit files; select Read + edit and Все доступные файлы to enable commands": "Для запуска команд выберите «Чтение и изменение» и «Все доступные файлы».",
		"this OAuth request does not permit commands or file editing":                                                  "Приложение запросило только чтение: команды и изменение файлов недоступны.",
		"this OAuth request does not permit file uploads":                                                              "Приложение запросило только чтение: загрузка файлов недоступна.",
		"choose a file access level":                                                                                   "Выберите уровень доступа к файлам.",
		"choose where file access applies":                                                                             "Выберите, на каких машинах действует доступ к файлам.",
		"the entire fleet is only available with Все доступные файлы; folder grants require selected machines":         "Весь флот доступен только с вариантом «Все доступные файлы»; для отдельных папок выберите машины.",
		"select at least one verified machine":                                                                         "Выберите хотя бы одну подтверждённую машину.",
		"a selected machine is no longer verified or does not support selected-folder access":                          "Одна из выбранных машин не подтверждена или не поддерживает доступ по папкам.",
		"selected folders require canonical absolute paths, for example /srv/project":                                  "Для папок указывайте абсолютные пути без «..» и лишних слэшей, например /srv/project.",
		"enter at least one absolute folder path for every selected machine":                                           "Для каждой выбранной машины укажите хотя бы одну папку.",
		"selected machine does not enforce folder limits":                                                              "Выбранная машина не поддерживает ограничения по папкам.",
		"selected machines do not expose the requested tools":                                                          "На выбранных машинах нет запрошенных инструментов.",
		"file transfer requires canonical absolute folder paths below the filesystem root":                             "Для передачи файлов указывайте абсолютные пути папок, например /srv/project.",
		"specify at least one folder for each selected file transfer action":                                           "Для каждого выбранного действия укажите хотя бы одну папку.",
		"choose an existing bounded profile that can be delegated":                                                     "Выберите существующий профиль, который можно передавать.",
		"operation history unavailable; no change applied":                                                             "Журнал операций недоступен, права не изменены. Повторите позже.",
		"unknown file access level":                                                                                    "Неизвестный уровень доступа к файлам.",
		"folders need a file access level":                                                                             "Для папок выберите уровень доступа к файлам.",
		"commands need file editing and all files":                                                                     "Для запуска команд нужны «читать и изменять» и «все файлы»: папки не ограничивают команды.",
		"folders must be canonical absolute paths below the filesystem root":                                           "Папки — абсолютные пути без «..» и лишних слэшей, например /srv/project.",
		"a selected machine is no longer verified":                                                                     "Одна из машин больше не подтверждена. Обновите страницу.",
		"a selected machine does not enforce folder limits":                                                            "Одна из машин не поддерживает ограничение по папкам.",
		"enter at least one folder for a folder limit":                                                                 "Укажите хотя бы одну папку.",
		"select at least one machine or the new machines":                                                              "Выберите хотя бы одну машину или включите новые машины флота.",
		"previous OAuth grants could not be safely replaced; no consent change applied":                                "Не удалось заменить прежние ключи подключения. Повторите подключение.",
	} {
		if err.Error() == text {
			return russian
		}
	}
	if errors.Is(err, errOAuthReconnectChanged) {
		return restart
	}
	return "Не удалось подтвердить подключение. Начните подключение заново."
}
