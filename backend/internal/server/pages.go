package server

import (
	"html/template"
	"net/http"
)

const layout = `<!doctype html><html lang="it"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} – Botless</title><style>
:root{color-scheme:light dark;--bg:#f6f6f4;--card:#fff;--fg:#1c1c1a;--mut:#63635e;--line:#dcdcd6;--acc:#1f5f4a;--on:#fff;--err:#a32020}
@media(prefers-color-scheme:dark){:root{--bg:#161615;--card:#20201e;--fg:#eeeee9;--mut:#a3a39c;--line:#383835;--acc:#7cc7ab;--on:#10241c;--err:#ff9a92}}
*{box-sizing:border-box}body{margin:0;font:16px/1.5 system-ui,sans-serif;background:var(--bg);color:var(--fg);display:grid;place-items:center;min-height:100vh;padding:1rem}
main{background:var(--card);border:1px solid var(--line);border-radius:12px;padding:2rem;width:100%;max-width:24rem}
h1{font-size:1.25rem;margin:0 0 1rem}p{margin:0 0 1rem;color:var(--mut)}label{display:block;font-weight:600;margin-bottom:.35rem}
input{width:100%;font:inherit;padding:.6rem .7rem;border:1px solid var(--line);border-radius:8px;background:var(--bg);color:var(--fg)}
button,.b{display:block;width:100%;font:inherit;font-weight:600;text-align:center;text-decoration:none;padding:.65rem;border-radius:8px;border:1px solid var(--acc);background:var(--acc);color:var(--on);margin-top:.75rem;cursor:pointer}
.b,button.alt{background:transparent;color:var(--fg);border-color:var(--line)}:focus-visible{outline:2px solid var(--acc);outline-offset:2px}.err{color:var(--err)}hr{border:0;border-top:1px solid var(--line);margin:1.25rem 0 .5rem}
</style></head><body><main><h1>{{.Title}}</h1>{{template "body" .Data}}</main></body></html>`

func tmpl(body string) *template.Template {
	return template.Must(template.Must(template.New("p").Parse(layout)).Parse(`{{define "body"}}` + body + `{{end}}`))
}

var (
	messageTmpl   = tmpl(`<p>{{.}}</p>`)
	connectedTmpl = tmpl(`<p>{{.}}</p><a class="b" href="/app/#/impostazioni/integrazioni">Apri Botless nel browser</a>`)
	loginTmpl     = tmpl(`{{with .Error}}<p class="err" role="alert">{{.}}</p>{{end}}
<form method="post" action="/login"><input type="hidden" name="next" value="{{.Next}}"><label for="e">Email</label>
<input id="e" name="email" type="email" autocomplete="email" required autofocus><button>Continua</button></form>
{{if .Providers}}<hr>{{end}}{{range .Providers}}<a class="b" href="/login/oidc/{{.ID}}?next={{$.Next}}">Continua con {{.Name}}</a>{{end}}`)
	codeTmpl = tmpl(`{{with .Error}}<p class="err" role="alert">{{.}}</p>{{end}}<p>Abbiamo inviato un codice a {{.Email}}.</p>
<form method="post" action="/login/code"><input type="hidden" name="next" value="{{.Next}}"><input type="hidden" name="email" value="{{.Email}}">
<label for="c">Codice</label><input id="c" name="code" inputmode="numeric" autocomplete="one-time-code" maxlength="7" required autofocus><button>Accedi</button></form>
<a class="b" href="/login?next={{.Next}}">Usa un altro indirizzo</a>`)
	consentTmpl = tmpl(`<p><strong>{{.App}}</strong> ({{.Host}}) potrà {{if .Read}}leggere{{else}}leggere e modificare{{end}} le tue riunioni e le tue note come {{.Email}}.</p>
<form method="post" action="{{.Action}}"><input type="hidden" name="token" value="{{.Token}}"><button>Consenti</button><button class="alt" name="deny" value="1">Annulla</button></form>`)
)

func page(w http.ResponseWriter, status int, title string, t *template.Template, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = t.Execute(w, map[string]any{"Title": title, "Data": data})
}
