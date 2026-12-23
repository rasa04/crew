package api

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

type ctxKey struct{}

func uiToken(dir string) (string, error) {
	path := filepath.Join(dir, "ui.token")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if t := strings.TrimSpace(string(b)); t != "" {
		return t, nil
	}
	t := rand.Text()
	return t, platform.WriteFile(path, []byte(t))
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
				hash := a.hash()
				if err := a.checkPasskey(r, c); err != nil {
					if d := a.wait("addr:" + clientIP(r).String()); d > 0 { // the page counts the wait down, as the password's
						w.Header().Set("Retry-After", strconv.Itoa(int(d/time.Second)+1))
					}
					return nil, err
				}
				return map[string]bool{"ok": true}, a.signIn(w, r, hash)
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
				loginPage(w, r)
				return
			}
			http.Error(w, "This tab is not signed in. Sign in on Crew's page, or run `crew ui` in a terminal: it opens Crew signed in.", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	})
}

// gzipFrom: a JSON answer shorter than this goes as it is.
const gzipFrom = 1 << 10

var gzPool = sync.Pool{New: func() any { z, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed); return z }}

// gzipped compresses the JSON a browser takes compressed: a room's entries
// and the list of rooms go in a fifth of their bytes, which a phone on the
// tailnet feels. A stream, a file and a short answer go as they are.
func gzipped(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		g := &gzWriter{ResponseWriter: w}
		defer g.close()
		next.ServeHTTP(g, r)
	})
}

// gzWriter decides at an answer's first bytes: writeJSON writes one whole.
type gzWriter struct {
	http.ResponseWriter
	z     *gzip.Writer
	began bool
}

func (g *gzWriter) WriteHeader(code int) {
	g.began = true // an error's answer, a redirect: short
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzWriter) Write(b []byte) (int, error) {
	if h := g.Header(); !g.began && len(b) >= gzipFrom && h.Get("Content-Type") == "application/json" && h.Get("Content-Encoding") == "" {
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		g.z = gzPool.Get().(*gzip.Writer)
		g.z.Reset(g.ResponseWriter)
	}
	g.began = true
	if g.z != nil {
		return g.z.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

// Unwrap: a stream flushes the writer under this one.
func (g *gzWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *gzWriter) close() {
	if g.z != nil {
		g.z.Close()
		gzPool.Put(g.z)
	}
}
