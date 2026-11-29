package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type ctxKey struct{}

func uiToken(dir string) (string, error) {
	path := filepath.Join(dir, "ui.token")
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	t := rand.Text()
	return t, os.WriteFile(path, []byte(t), 0o600)
}

// guard lets only our own page in: a request from this machine, a private
// network or the tailnet, at a Host of ours (no DNS rebinding), signed in by
// the token cookie or a session of the account (auth.go), from our own origin
// on the login and every write. Browser writes are the human's.
// CREW_UI_HOSTS names, comma-separated and exact, the hosts a proxy in front
// serves the page at over https: tailscale serve's <machine>.<tailnet>.ts.net.
func guard(next http.Handler, token, addr string, a *auth) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	hosts := newHostCheck(addr)
	// Cookies ignore the port: two daemons on one host must not log each other out.
	cookie := &http.Cookie{Name: "crew-" + port, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode}
	a.cookie = "crew-s-" + port
	valid := func(t string) bool { return subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nearRequest(r) {
			http.Error(w, "Crew answers this machine, its networks and its tailnet only", http.StatusForbidden)
			return
		}
		if !hosts.ok(r.Host) {
			http.Error(w, "bad host", http.StatusForbidden)
			return
		}
		signIn := func() {
			c := *cookie
			if secure(r) { // a phone's home-screen app stays signed in between launches
				c.Secure, c.MaxAge = true, 400*24*3600
			}
			http.SetCookie(w, &c)
		}
		if t := r.URL.Query().Get("t"); t != "" && r.URL.Path == "/" {
			if !valid(t) {
				http.Error(w, "bad token", http.StatusForbidden)
				return
			}
			signIn()
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		c, err := r.Cookie(cookie.Name)
		for _, old := range []string{"veche-" + port, "veche"} { // a tab signed in under an older cookie's name moves over to this one
			if err == nil {
				break
			}
			if c, err = r.Cookie(old); err == nil && valid(c.Value) {
				signIn()
			}
		}
		byToken, sess := err == nil && valid(c.Value), ""
		if !byToken {
			sess = a.session(w, r)
		}
		switch r.URL.Path { // the app's own files hold nothing secret: a worker's update or an icon may come without the cookie
		case "/manifest.webmanifest":
			start := "/"
			if byToken { // a session's device signs in again by its password: the token is not given out
				start += "?t=" + url.QueryEscape(token)
			}
			serveManifest(w, start)
			return
		case "/sw.js", "/icon.png":
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/fonts/") { // the login is drawn in Crew's own typeface
			next.ServeHTTP(w, r)
			return
		}
		// A page on another port of this host is same-site: it carries the cookie.
		// Only our own page calls the API; opening a page from a link is fine.
		site := r.Header.Get("Sec-Fetch-Site")
		nav := r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate" && !strings.HasPrefix(r.URL.Path, "/api/")
		if site != "" && site != "same-origin" && site != "none" && !nav {
			http.Error(w, "not from Crew's page", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host && o != "https://"+r.Host {
				http.Error(w, "bad origin", http.StatusForbidden)
				return
			}
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/login": // the page asks whether to show its login, and what it says
			writeJSON(w, map[string]bool{"in": byToken || sess != "", "set": a.isSet()})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/login":
			a.login(w, r)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/login/passkey/begin":
			takes(func(r *http.Request, _ struct{}) (any, error) { return a.passkeyOptions(r, false) })(w, r)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/login/passkey":
			takes(func(r *http.Request, c credential) (any, error) {
				if err := a.checkPasskey(r, c); err != nil {
					if d := a.wait("addr:" + clientIP(r).String()); d > 0 { // the page counts the wait down, as the password's
						w.Header().Set("Retry-After", strconv.Itoa(int(d/time.Second)+1))
					}
					return nil, err
				}
				a.signIn(w, r)
				return map[string]bool{"ok": true}, nil
			})(w, r)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/logout":
			a.signOut(w, r)
			c := *cookie
			c.Value, c.MaxAge = "", -1
			http.SetCookie(w, &c)
			writeJSON(w, map[string]bool{"ok": true})
			return
		}
		if !byToken && sess == "" {
			if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") {
				loginPage(w)
				return
			}
			http.Error(w, "This tab is not signed in. Sign in on Crew's page, or run `crew ui` in a terminal: it opens Crew signed in.", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	})
}
