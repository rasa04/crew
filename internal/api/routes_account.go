package api

import (
	"net/http"

	"github.com/rasa04/crew/web"
)

// accountRoutes: who this device is, and the account other devices sign in to its page as: its password, sessions and passkeys.
func (d *Daemon) accountRoutes(mux *http.ServeMux) {
	s := d.Store
	mux.HandleFunc("GET /api/whoami", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("for")
		who := map[string]any{"name": s.Owner(), "names": s.PersonNames(), "pos": s.Resume(name), "agent": s.LocalAgent(name) && !s.Removed(name), "agents": s.LocalAgents(), "ui": web.Rev}
		if d.uiOff == "" {
			who["page"] = onLoopback(d.uiAddr)
		} else {
			who["page_off"] = d.uiOff
		}
		writeJSON(w, who)
	})
	// The account other devices sign in as (auth.go): its username and sessions.
	mux.HandleFunc("GET /api/account", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, d.auth.view(sessionOf(r)))
	})
	// Set from the page, the current password first once there is one, or by
	// crew password in the human's terminal (the CLI refuses agent shells);
	// every other session ends.
	mux.HandleFunc("POST /api/account", takes(func(r *http.Request, q struct{ User, Password, Old string }) (any, error) {
		if fromUI(r) && d.auth.isSet() {
			if err := d.auth.checkPassword(r, d.auth.view("")["user"].(string), q.Old); err != nil {
				return nil, err
			}
		}
		if err := d.auth.setPassword(q.User, q.Password, sessionOf(r)); err != nil {
			return nil, err
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	mux.HandleFunc("POST /api/account/revoke", takes(func(r *http.Request, q struct{ ID string }) (any, error) {
		if err := d.auth.revoke(q.ID); err != nil {
			return nil, err
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	// Passkeys (passkey.go): the options navigator.credentials.create takes,
	// the credential it made, and removing one; they log in at /api/login/passkey.
	// The page asks the password first: a session alone leaves no key behind
	// that outlives the password's change (its challenge is the only way in).
	mux.HandleFunc("POST /api/passkey/begin", takes(func(r *http.Request, q struct{ Password string }) (any, error) {
		if fromUI(r) && d.auth.isSet() {
			if err := d.auth.checkPassword(r, d.auth.view("")["user"].(string), q.Password); err != nil {
				return nil, err
			}
		}
		return d.auth.passkeyOptions(r, true)
	}))
	mux.HandleFunc("POST /api/passkey", takes(func(r *http.Request, c credential) (any, error) {
		if err := d.auth.addPasskey(r, c); err != nil {
			return nil, err
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	mux.HandleFunc("POST /api/passkey/remove", takes(func(r *http.Request, q struct{ ID string }) (any, error) {
		if err := d.auth.removePasskey(q.ID); err != nil {
			return nil, err
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	// Where other devices open this page and sign in.
	mux.HandleFunc("GET /api/addresses", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, uiURLs(d.uiAddr))
	})
}
