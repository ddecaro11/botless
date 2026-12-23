package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"

	"github.com/ddecaro11/botless/backend/internal/store"
)

func (s *Server) saml(workspace, metadata string) (*saml.ServiceProvider, error) {
	m, err := samlsp.ParseMetadata([]byte(metadata))
	if err != nil {
		return nil, err
	}
	base := s.PublicURL + "/login/saml/" + workspace
	meta, _ := url.Parse(base + "/metadata")
	acs, _ := url.Parse(base + "/acs")
	return &saml.ServiceProvider{EntityID: meta.String(), MetadataURL: *meta, AcsURL: *acs, IDPMetadata: m, AuthnNameIDFormat: saml.EmailAddressNameIDFormat}, nil
}

func (s *Server) samlRoutes() {
	load := func(r *http.Request) (*saml.ServiceProvider, error) {
		id := r.PathValue("workspace")
		var c sso
		if err := s.DB.QueryRow(r.Context(), `SELECT sso FROM workspaces WHERE id=$1`, id).Scan(&c); err != nil {
			return nil, err
		}
		if c.Type != "saml" {
			return nil, errNotFound
		}
		return s.saml(id, c.Metadata)
	}
	no := func(w http.ResponseWriter, msg string) { page(w, 400, "Accesso non riuscito", messageTmpl, msg) }
	s.mux.HandleFunc("GET /login/saml/{workspace}/metadata", func(w http.ResponseWriter, r *http.Request) {
		// Needed before the company has given us its own metadata.
		id := r.PathValue("workspace")
		base := s.PublicURL + "/login/saml/" + url.PathEscape(id)
		w.Header().Set("Content-Type", "application/samlmetadata+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="` + base + `/metadata"><SPSSODescriptor AuthnRequestsSigned="false" WantAssertionsSigned="true" protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><NameIDFormat>urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress</NameIDFormat><AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="` + base + `/acs" index="1"/></SPSSODescriptor></EntityDescriptor>`))
	})
	s.mux.HandleFunc("GET /login/saml/{workspace}", func(w http.ResponseWriter, r *http.Request) {
		sp, err := load(r)
		if err != nil {
			no(w, "L'accesso aziendale non è configurato.")
			return
		}
		req, err := sp.MakeAuthenticationRequest(sp.GetSSOBindingLocation(saml.HTTPRedirectBinding), saml.HTTPRedirectBinding, saml.HTTPPostBinding)
		if err != nil {
			no(w, "Il sistema di accesso dell'azienda non è configurato correttamente.")
			return
		}
		relay := store.NewID("sso")
		if _, err := s.DB.Exec(r.Context(), `INSERT INTO sso_requests (id, workspace_id, request_id, next, expires_at) VALUES ($1,$2,$3,$4, now() + interval '10 minutes')`, relay, r.PathValue("workspace"), req.ID, next(r.FormValue("next"))); err != nil {
			no(w, "Servizio temporaneamente non disponibile.")
			return
		}
		to, err := req.Redirect(relay, sp)
		if err != nil {
			no(w, "Il sistema di accesso dell'azienda non è configurato correttamente.")
			return
		}
		// The answer is a POST from another site: only SameSite=None reaches it.
		c := &http.Cookie{Name: "botless_saml", Value: relay, Path: "/login/saml", MaxAge: 600, HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode}
		http.SetCookie(w, c)
		http.Redirect(w, r, to.String(), http.StatusSeeOther)
	})
	s.mux.HandleFunc("POST /login/saml/{workspace}/acs", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		ws := r.PathValue("workspace")
		sp, err := load(r)
		if err != nil {
			no(w, "L'accesso aziendale non è configurato.")
			return
		}
		relay := r.PostFormValue("RelayState")
		// Same browser that started: otherwise somebody could sign a victim
		// into the attacker's account.
		if c, err := r.Cookie("botless_saml"); !s.Dev && (err != nil || c.Value != relay) {
			no(w, "Avvia l'accesso da Botless.")
			return
		}
		var request, n string
		if s.DB.QueryRow(r.Context(), `DELETE FROM sso_requests WHERE id=$1 AND workspace_id=$2 AND expires_at > now() RETURNING request_id, next`, relay, ws).Scan(&request, &n) != nil {
			no(w, "La richiesta di accesso è scaduta. Riprova.")
			return
		}
		a, err := sp.ParseResponse(r, []string{request})
		if err != nil {
			no(w, "La risposta del sistema di accesso non è valida.")
			return
		}
		email, name := "", ""
		if a.Subject != nil && a.Subject.NameID != nil {
			email = a.Subject.NameID.Value
		}
		for _, st := range a.AttributeStatements {
			for _, at := range st.Attributes {
				if len(at.Values) == 0 {
					continue
				}
				k := strings.ToLower(at.Name[strings.LastIndexAny(at.Name, "/:")+1:])
				switch v := at.Values[0].Value; k {
				case "email", "emailaddress", "mail", "0.9.2342.19200300.100.1.3":
					email = v
				case "displayname", "name":
					if !strings.Contains(v, "@") {
						name = v
					}
				}
			}
		}
		var ok bool
		_ = s.DB.QueryRow(r.Context(), `SELECT true FROM workspace_domains WHERE domain=$1 AND workspace_id=$2 AND verified_at IS NOT NULL`, domainOf(email), ws).Scan(&ok)
		if !ok {
			no(w, "L'indirizzo "+email+" non appartiene ai domini verificati dell'azienda.")
			return
		}
		s.enter(w, r, email, name, ws, n)
	})
}
