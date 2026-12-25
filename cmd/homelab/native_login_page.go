package main

import (
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"

	"golang.org/x/text/language"
)

//go:embed native_login_mark.png
var nativeLoginMark []byte

type nativeLoginText struct{ RefusedTitle, ExpiredTitle, Text string }

// The texts of the Windows program's own page after a sign-in
// (clients/windows/Kombify.Homelab.Client/SignInPageMessages.*.resx); the first
// language is the one for everybody else.
var (
	nativeLoginLanguages = []language.Tag{language.English, language.German, language.Spanish, language.French,
		language.Arabic, language.Hindi, language.SimplifiedChinese}
	nativeLoginTexts = []nativeLoginText{
		{"The sign-in didn’t work", "This sign-in link is no longer valid", "Go back to the Homelab Runtime window and sign in again."},
		{"Die Anmeldung hat nicht geklappt", "Dieser Anmeldelink gilt nicht mehr", "Geh zurück zum Fenster von Homelab Runtime und melde dich dort noch einmal an."},
		{"No se ha podido iniciar sesión", "Este enlace de inicio de sesión ya no es válido", "Vuelve a la ventana de Homelab Runtime e inicia sesión de nuevo."},
		{"La connexion n’a pas abouti", "Ce lien de connexion n’est plus valable", "Revenez à la fenêtre Homelab Runtime et connectez-vous à nouveau."},
		{"لم ينجح تسجيل الدخول", "لم يعد رابط تسجيل الدخول هذا صالحًا", "ارجع إلى نافذة Homelab Runtime وسجّل الدخول مرة أخرى."},
		{"साइन इन नहीं हो सका", "यह साइन-इन लिंक अब मान्य नहीं है", "Homelab Runtime विंडो पर वापस जाएँ और दोबारा साइन इन करें।"},
		{"登录未成功", "此登录链接已失效", "请返回 Homelab Runtime 窗口并重新登录。"},
	}
	nativeLoginMatcher = language.NewMatcher(nativeLoginLanguages)
)

var nativeLoginPage = template.Must(template.New("native login").Parse(`<!doctype html>
<html lang="{{.Language}}" dir="{{.Direction}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="color-scheme" content="light dark"><title>Homelab Runtime</title>
<style>
:root{--background:oklch(0.9749 0.0025 228.8);--foreground:oklch(0.1572 0.0039 229.1);--muted-foreground:oklch(0.4572 0.0124 248.1);--border:oklch(0.1572 0.0039 229.1 / 14%)}
@media (prefers-color-scheme:dark){:root{--background:oklch(0.1572 0.0039 229.1);--foreground:oklch(0.9674 0.0013 286.4);--muted-foreground:oklch(0.7118 0.0129 286.1);--border:oklch(0.9674 0.0013 286.4 / 14%)}}
html,body{height:100%;margin:0}body{display:grid;place-items:center;background:var(--background);color:var(--foreground);font-family:"Segoe UI Variable Text","Segoe UI",system-ui,sans-serif}
main{width:min(520px,calc(100vw - 32px));display:flex;flex-direction:column;align-items:center;text-align:center;gap:20px}
.mark{width:64px;height:64px;border-radius:16px;background:#fff;border:1px solid var(--border);display:grid;place-items:center}.mark img{width:40px;height:40px}
h1{margin:0;font-size:22px;line-height:1.3;font-weight:600}
p{margin:0;max-width:44ch;text-wrap:balance;color:var(--muted-foreground);font-size:15px;line-height:1.5}
</style></head><body><main role="alert"><div class="mark"><img src="{{.Mark}}" alt=""></div><h1>{{.Title}}</h1><p>{{.Text}}</p></main></body></html>
`))

// nativeLoginRefusal answers the browser of a person whose sign-in for the
// Windows program ends on this server instead of in the program.
func nativeLoginRefusal(w http.ResponseWriter, r *http.Request, status int) {
	accepted, _, _ := language.ParseAcceptLanguage(r.Header.Get("Accept-Language"))
	_, index, _ := nativeLoginMatcher.Match(accepted...)
	text := nativeLoginTexts[index]
	title := text.RefusedTitle
	if status == http.StatusGone || status == http.StatusBadRequest {
		title = text.ExpiredTitle
	}
	direction := "ltr"
	if nativeLoginLanguages[index] == language.Arabic {
		direction = "rtl"
	}
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Vary", "Accept-Language")
	w.WriteHeader(status)
	_ = nativeLoginPage.Execute(w, struct {
		Language, Direction, Title, Text string
		Mark                             template.URL
	}{nativeLoginLanguages[index].String(), direction, title, text.Text,
		template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(nativeLoginMark))}) // #nosec G203 -- our own embedded picture
}
