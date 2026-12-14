package hub

import (
	"html/template"
	"net/http"
	"net/url"
)

func (s *Server) renderRegistrationRecovery(w http.ResponseWriter, r *http.Request, q url.Values, resource string) {
	w.Header().Set("X-Frame-Options", "DENY")
	if !s.authenticatedAdminCookie(r) {
		login := r.Clone(r.Context())
		login.URL.RawQuery = url.Values{"next": {"/oauth/authorize?" + q.Encode()}}.Encode()
		s.renderAdminLogin(w, login, "")
		return
	}
	id, callback := q.Get("client_id"), q.Get("redirect_uri")
	host := "не определён"
	if u, err := url.Parse(callback); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	releaseAuthAdmission(r)
	eligible := s.allowedResource(resource, r) && (s.allowedRedirect(callback) || isHTTPSOAuthRedirect(callback)) &&
		(!s.effectiveBearerSecurityProfile().RequirePKCE || validPKCEParameters(q.Get("code_challenge"), q.Get("code_challenge_method"), callback)) &&
		s.checkOriginalRegistration(id, callback, false) == nil
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	registrationRecoveryPage.Execute(w, struct {
		Client, Callback, Host string
		Eligible               bool
	}{id, callback, host, eligible})
}

var registrationRecoveryPage = template.Must(template.New("registration").Parse(`<!doctype html>
<html lang="ru"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Регистрация OAuth · BezHands</title>
<style>body{color-scheme:light dark;background:Canvas;color:CanvasText;font:17px/1.5 system-ui;margin:8vh auto;padding:1rem;max-width:38rem;overflow-wrap:anywhere}code,strong{display:block;white-space:pre-wrap;direction:ltr;unicode-bidi:isolate}button{font:inherit;padding:.6em;margin:.3em 0;cursor:pointer}</style>
<main><h1>Регистрация OAuth не найдена</h1>
<p>Публичный ID клиента<code id="client">{{.Client}}</code></p>
<p>Адрес возврата<code id="callback">{{.Callback}}</code></p>
<p>Хост возврата<strong id="hostname">{{.Host}}</strong></p>
{{if .Eligible}}<p>ID и адрес возврата точно совпадают с действующей записью в архиве. Это не подтверждает личность приложения. Проверьте хост перед продолжением.</p>
<p>Восстановление вернёт исходную регистрацию. Права вы подтвердите отдельно.</p>
<button id="restore">Восстановить исходную регистрацию</button>
{{else}}<p>Данные запроса не проверены. Восстановление недоступно. Начните новую регистрацию в приложении-клиенте.</p>{{end}}
<button id="cancel">Отмена</button><p role="alert"></p></main>
<script>
const main=document.querySelector('main'), restore=document.querySelector('#restore'), cancel=document.querySelector('#cancel');
cancel.onclick=()=>{main.textContent='Подключение отменено. Можно закрыть вкладку.'};
if(restore) restore.onclick=async()=>{
 restore.disabled=cancel.disabled=true;
 try {
  const result=await fetch('/admin/api/oauth/recover-registration',{method:'POST',mode:'same-origin',redirect:'error',headers:{'Content-Type':'application/json'},body:JSON.stringify({client_id:document.querySelector('#client').textContent,redirect_uri:document.querySelector('#callback').textContent})});
  if(result.ok && (await result.json()).ok===true){location.reload();return}
 } catch {}
 cancel.disabled=false;
 document.querySelector('[role=alert]').textContent='Не удалось подтвердить восстановление. Обновите страницу для повторной проверки.';
};
</script></html>`))
