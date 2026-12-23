package api

// Signing in from other devices: the page listens on every interface, takes
// requests only from this machine, private networks and the tailnet, and lets
// in a browser that brings the token (crew ui, the phone's link) or a session
// of the owner's account, opened by a username and password or a passkey.
//
// The account lives in auth.json: the password's hash, the passkeys, and the
// sessions, each kept as its cookie's SHA-256 alone.

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/web"
)

const sessionTTL = 30 * 24 * time.Hour // since it was last seen: a session in use stays

var hashIter = 600_000 // pbkdf2-sha256, OWASP's floor; fewer in tests alone

// near: where a request may come from: this machine, private networks, the
// tailnet (100.64.0.0/10, fd7a:115c:a1e0::/48), IPv6 ULA and link-local (the
// AAAA Bonjour gives <hostname>.local).
var near = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	cgnat, netip.MustParsePrefix("fd7a:115c:a1e0::/48"), netip.MustParsePrefix("fd00::/8"), netip.MustParsePrefix("fe80::/10"),
}

// cgnat: the tailnet's IPv4 range, which is carrier-grade NAT's too (RFC 6598).
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func isNear(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("") // a prefix holds no address with a zone: fe80::1%en0
	return slices.ContainsFunc(near, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// nearRequest: whether a request comes from near; one from 100.64.0.0/10 is
// the tailnet's only when it came in on a tunnel or through a proxy on this
// machine (tailscale serve): on a carrier's link, its other subscribers come
// from there too.
func nearRequest(r *http.Request) bool {
	ip := clientIP(r)
	if !cgnat.Contains(ip) {
		return isNear(ip)
	}
	if ap, _ := netip.ParseAddrPort(r.RemoteAddr); ap.Addr().Unmap().IsLoopback() {
		return true
	}
	la, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return la != nil && onTunnel(la.String())
}

// onTunnel: whether addr (host:port) is on a point-to-point interface of this
// machine's: utun, tailscale0.
func onTunnel(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		as, _ := i.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && err == nil && i.Flags&net.FlagPointToPoint != 0 && n.IP.Equal(ap.Addr().Unmap().AsSlice()) {
				return true
			}
		}
	}
	return false
}

// clientIP: who sent the request; behind a proxy on this machine (tailscale
// serve), the address it was forwarded for, none when that does not read.
func clientIP(r *http.Request) netip.Addr {
	ap, _ := netip.ParseAddrPort(r.RemoteAddr)
	ip := ap.Addr().Unmap()
	if fs := r.Header.Values("X-Forwarded-For"); ip.IsLoopback() && len(fs) > 0 {
		f := fs[len(fs)-1] // the proxy appends the address it saw, to the client's line or on one of its own
		f = strings.TrimSpace(f[strings.LastIndex(f, ",")+1:])
		p, err := netip.ParseAddr(f)
		if err != nil {
			ap, _ := netip.ParseAddrPort(f)
			p = ap.Addr()
		}
		return p.Unmap()
	}
	return ip
}

// ifaceAddrs: this machine's addresses, but loopback and link-local.
func ifaceAddrs() []netip.Addr {
	as, _ := net.InterfaceAddrs()
	var out []netip.Addr
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
				out = append(out, ip.Unmap())
			}
		}
	}
	return out
}

// localName: <hostname>.local, the name Bonjour gives this machine on the LAN.
// ponytail: os.Hostname, which on a Mac may differ from scutil's LocalHostName.
func localName() string {
	h, _ := os.Hostname()
	if h = strings.TrimSuffix(strings.ToLower(h), ".local"); h == "" {
		return ""
	}
	return h + ".local"
}

// proxyHosts: CREW_UI_HOSTS, the names a proxy serves the page at over https.
func proxyHosts() []string {
	var out []string
	for h := range strings.SplitSeq(platform.Getenv("UI_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" { // as hostCheck reads a request's
			out = append(out, h)
		}
	}
	return out
}

// hostCheck holds the Host names the page answers at (no DNS rebinding): the
// loopback names, this machine's addresses with the port, <hostname>.local
// and CREW_UI_HOSTS. The addresses change with the network: a name not found
// reads them again, at most every 30 seconds.
type hostCheck struct {
	port  string
	fixed map[string]bool
	mu    sync.Mutex
	iface map[string]bool
	at    time.Time
}

func newHostCheck(addr string) *hostCheck {
	_, port, _ := net.SplitHostPort(addr)
	h := &hostCheck{port: port, fixed: map[string]bool{addr: true, "localhost:" + port: true, "127.0.0.1:" + port: true, "[::1]:" + port: true}}
	if n := localName(); n != "" {
		h.fixed[n+":"+port] = true
	}
	for _, p := range proxyHosts() {
		h.fixed[p] = true
	}
	return h
}

func (h *hostCheck) ok(host string) bool {
	host = strings.ToLower(host)
	if h.fixed[host] {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.iface[host] && time.Since(h.at) > 30*time.Second {
		h.iface, h.at = map[string]bool{}, time.Now()
		for _, ip := range ifaceAddrs() {
			h.iface[net.JoinHostPort(ip.String(), h.port)] = true
		}
	}
	return h.iface[host]
}

// uiURLs: where other devices reach this page: its LAN and tailnet addresses
// and <hostname>.local when it listens on every interface, the one it listens
// on otherwise, and CREW_UI_HOSTS over https.
func uiURLs(addr string) []string {
	host, port, _ := net.SplitHostPort(addr)
	ip, err := netip.ParseAddr(host)
	out := []string{} // a list, empty when only this machine reaches it
	switch {
	case host == "" || err == nil && ip.IsUnspecified():
		for _, a := range ifaceAddrs() {
			if isNear(a) {
				out = append(out, "http://"+net.JoinHostPort(a.String(), port))
			}
		}
		if n := localName(); n != "" {
			out = append(out, "http://"+n+":"+port)
		}
	case err != nil || !ip.IsLoopback():
		out = append(out, "http://"+addr)
	}
	for _, h := range proxyHosts() {
		out = append(out, "https://"+h)
	}
	return out
}

// account is the owner's, the one a browser signs in as.
type account struct {
	User     string    `json:"user,omitempty"`
	Hash     string    `json:"hash,omitempty"` // pbkdf2-sha256$<iterations>$<salt>$<key>, base64
	Passkeys []passkey `json:"passkeys,omitempty"`
	Handle   string    `json:"handle,omitempty"` // the WebAuthn user handle its passkeys carry, base64url
	Sessions []session `json:"sessions,omitempty"`
}

// passkey: a WebAuthn credential of the owner's, registered while signed in;
// its login opens a session as the password's does (auth.signIn).
type passkey struct {
	ID        string `json:"id"`  // the credential's id, base64url
	Key       []byte `json:"key"` // its COSE public key
	Alg       int    `json:"alg"`
	SignCount uint32 `json:"signCount"`
	UV        bool   `json:"uv,omitempty"` // registered with the user verified: it logs in so
	Name      string `json:"name,omitempty"`
	Created   int64  `json:"created"`
}

type session struct {
	Hash    string `json:"hash"` // SHA-256 of the cookie's value, hex: the value itself is never kept
	Created int64  `json:"created"`
	Seen    int64  `json:"seen"`
	Agent   string `json:"agent,omitempty"` // the browser's User-Agent
	Addr    string `json:"addr,omitempty"`
}

// sessionView: a session as the page lists it, by an id it revokes it with.
type sessionView struct {
	ID      string `json:"id"`
	Created int64  `json:"created"`
	Seen    int64  `json:"seen"`
	Agent   string `json:"agent,omitempty"`
	Addr    string `json:"addr,omitempty"`
	Current bool   `json:"current,omitempty"`
}

func (s session) id() string { return s.Hash[:min(16, len(s.Hash))] }

// auth keeps the account and its sessions, and counts failed logins.
type auth struct {
	path   string
	cookie string // the session cookie's name, crew-s-<port>: the guard sets it
	mu     sync.Mutex
	acct   account
	fails  map[string]*failures // by "addr:<ip>" and "user:<name>"
	// the passkey challenges given out, by "<kind>:<challenge>" (passkey.go)
	challenges map[string]time.Time
	// one password is checked at a time: guesses sent at once each see the last one's failure
	checking sync.Mutex
	ended    func(id string) // a session someone ended, not one run out: what goes with it ends too (its device's notifications)
}

type failures struct {
	n  int
	at time.Time
}

func loadAuth(dir string) *auth {
	a := &auth{path: filepath.Join(dir, "auth.json"), cookie: "crew-s", fails: map[string]*failures{}, challenges: map[string]time.Time{}, ended: func(string) {}}
	if err := platform.LoadJSON(a.path, &a.acct); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("auth.json: %v", err)
	}
	return a
}

// save writes auth.json, the sessions run out left behind; a.mu is held. What
// fails to be written (a full disk) holds until Crew restarts, no longer: the
// human who meant to keep someone out is told.
func (a *auth) save() error {
	now := time.Now()
	a.acct.Sessions = slices.DeleteFunc(a.acct.Sessions, func(s session) bool { return now.Sub(time.UnixMilli(s.Seen)) > sessionTTL })
	if err := platform.SaveJSON(a.path, a.acct); err != nil {
		log.Printf("auth.json: %v", err)
		return fmt.Errorf("this holds only until Crew restarts, it was not written: %w", err)
	}
	return nil
}

// end ends the sessions gone names; a.mu is held.
func (a *auth) end(gone func(session) bool) error {
	a.acct.Sessions = slices.DeleteFunc(a.acct.Sessions, func(s session) bool {
		if !gone(s) {
			return false
		}
		a.ended(s.id())
		return true
	})
	return a.save()
}

var errNoAccount = errors.New("no account is set yet: set one on Crew's page on that computer, or run crew password in its terminal")

func hashPassword(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	key, _ := pbkdf2.Key(sha256.New, password, salt, hashIter, 32)
	b := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", hashIter, b.EncodeToString(salt), b.EncodeToString(key))
}

func checkHash(hash, password string) bool {
	f := strings.Split(hash, "$")
	if len(f) != 4 || f[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(f[1])
	salt, err2 := base64.RawStdEncoding.DecodeString(f[2])
	want, err3 := base64.RawStdEncoding.DecodeString(f[3])
	if err != nil || err2 != nil || err3 != nil || iter < 1 {
		return false
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(key, want) == 1
}

// setPassword sets the account's username and password and ends every session
// but keep's (the page that changed it).
func (a *auth) setPassword(user, password, keep string) error {
	user = strings.TrimSpace(user)
	if user == "" || utf8.RuneCountInString(user) > 64 {
		return errors.New("a username, up to 64 characters")
	}
	if utf8.RuneCountInString(password) < 8 {
		return errors.New("a password of 8 characters at least")
	}
	h := hashPassword(password)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acct.User, a.acct.Hash = user, h
	return a.end(func(s session) bool { return s.Hash != keep })
}

// delay: how long a key waits after n failures: none for the first five, then
// a second doubling up to 15 minutes.
func delay(n int) time.Duration {
	if n < 5 {
		return 0
	}
	return min(time.Second<<min(n-5, 20), 15*time.Minute)
}

// wait: how long until a login under these keys may be tried.
func (a *auth) wait(keys ...string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	var w time.Duration
	for _, k := range keys {
		if f := a.fails[k]; f != nil {
			w = max(w, time.Until(f.at.Add(delay(f.n))))
		}
	}
	return w
}

// failed counts a failure under each key; passed forgets them.
// ponytail: kept in memory and forgotten after a quiet day; a restart forgets them too.
func (a *auth) failed(keys ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, f := range a.fails {
		if time.Since(f.at) > 24*time.Hour {
			delete(a.fails, k)
		}
	}
	for _, k := range keys {
		f := a.fails[k]
		if f == nil {
			f = &failures{}
			a.fails[k] = f
		}
		f.n, f.at = f.n+1, time.Now()
	}
}

func (a *auth) passed(keys ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, k := range keys {
		delete(a.fails, k)
	}
}

func failKeys(r *http.Request, user string) []string {
	return []string{"addr:" + clientIP(r).String(), "user:" + trim(strings.ToLower(strings.TrimSpace(user)), 64)} // setPassword's longest: any name a body brings keeps the map small
}

// checkPassword says whether user and password are the account's, one error
// for either wrong, and counts the failures; a wait still running, or another
// check under way, refuses before anything is checked.
func (a *auth) checkPassword(r *http.Request, user, password string) error {
	if !a.checking.TryLock() {
		return status{http.StatusTooManyRequests, errors.New("a login is being checked: try again in a moment")}
	}
	defer a.checking.Unlock()
	keys := failKeys(r, user)
	if w := a.wait(keys...); w > 0 {
		return status{http.StatusTooManyRequests, fmt.Errorf("too many failed logins: try again in %s", w.Truncate(time.Second)+time.Second)}
	}
	a.mu.Lock()
	acct := a.acct
	a.mu.Unlock()
	if acct.Hash == "" {
		return status{http.StatusConflict, errNoAccount}
	}
	uh, wh := sha256.Sum256([]byte(strings.TrimSpace(user))), sha256.Sum256([]byte(acct.User))
	okUser := subtle.ConstantTimeCompare(uh[:], wh[:]) == 1
	if okPass := checkHash(acct.Hash, password); !okUser || !okPass { // both checked: the time tells neither
		a.failed(keys...)
		return status{http.StatusUnauthorized, errors.New("wrong username or password")}
	}
	a.passed(keys...)
	return nil
}

func sessionHash(v string) string { h := sha256.Sum256([]byte(v)); return hex.EncodeToString(h[:]) }

func secure(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func (a *auth) setCookie(w http.ResponseWriter, r *http.Request, v string, age int) {
	http.SetCookie(w, &http.Cookie{Name: a.cookie, Value: v, Path: "/", MaxAge: age, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secure(r)})
}

// signIn opens a session for this browser: the password's login and the
// passkey's end here. hash: the password's when the login began; one changed
// while it was checked ended every session, and lets this one in no more.
func (a *auth) signIn(w http.ResponseWriter, r *http.Request, hash string) error {
	v := base64.RawURLEncoding.EncodeToString(randBytes(32))
	now := time.Now().UnixMilli()
	a.mu.Lock()
	if a.acct.Hash != hash {
		a.mu.Unlock()
		return status{http.StatusUnauthorized, errors.New("the password was changed just now: sign in again")}
	}
	a.acct.Sessions = append(a.acct.Sessions, session{Hash: sessionHash(v), Created: now, Seen: now, Agent: trim(r.UserAgent(), 200), Addr: clientIP(r).String()})
	a.save()
	a.mu.Unlock()
	a.setCookie(w, r, v, int(sessionTTL/time.Second))
	return nil
}

func randBytes(n int) []byte { b := make([]byte, n); rand.Read(b); return b }

// trim: the first n letters of s.
func trim(s string, n int) string {
	for i := range s {
		if n--; n < 0 {
			return s[:i]
		}
	}
	return s
}

// session: the hash of the live session the request's cookie names, "" if
// none; one in use is seen again (at most once a minute), its cookie renewed.
func (a *auth) session(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(a.cookie)
	if err != nil {
		return ""
	}
	h := sessionHash(c.Value)
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.acct.Sessions, func(s session) bool { return subtle.ConstantTimeCompare([]byte(s.Hash), []byte(h)) == 1 })
	if i < 0 {
		return ""
	}
	s, now := &a.acct.Sessions[i], time.Now()
	if now.Sub(time.UnixMilli(s.Seen)) > sessionTTL {
		a.save() // drops it
		return ""
	}
	if now.Sub(time.UnixMilli(s.Seen)) > time.Minute {
		s.Seen = now.UnixMilli()
		a.save()
		a.setCookie(w, r, c.Value, int(sessionTTL/time.Second))
	}
	return h
}

// live: whether the session with this hash is still open.
func (a *auth) live(h string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.ContainsFunc(a.acct.Sessions, func(s session) bool { return s.Hash == h })
}

// signOut ends the session the request's cookie names and clears the cookie.
func (a *auth) signOut(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(a.cookie); err == nil {
		h := sessionHash(c.Value)
		is := func(s session) bool { return s.Hash == h }
		a.mu.Lock()
		if slices.ContainsFunc(a.acct.Sessions, is) { // anyone may ask: with no session of theirs nothing is written
			a.end(is)
		}
		a.mu.Unlock()
	}
	a.setCookie(w, r, "", -1)
}

// revoke ends the session with this id.
func (a *auth) revoke(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	is := func(s session) bool { return s.id() == id }
	if !slices.ContainsFunc(a.acct.Sessions, is) {
		return status{http.StatusNotFound, errors.New("no such session")}
	}
	return a.end(is)
}

// view: the account as the page shows it; current: the asking page's session.
func (a *auth) view(current string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []sessionView{}
	for _, s := range a.acct.Sessions {
		out = append(out, sessionView{s.id(), s.Created, s.Seen, s.Agent, s.Addr, s.Hash == current})
	}
	keys := []passkeyView{}
	for _, p := range a.acct.Passkeys {
		keys = append(keys, passkeyView{p.ID, p.Name, p.Alg, p.Created})
	}
	return map[string]any{"user": a.acct.User, "set": a.acct.Hash != "", "sessions": out, "passkeys": keys}
}

func (a *auth) isSet() bool { return a.hash() != "" }

func (a *auth) hash() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.acct.Hash
}

// login: POST /api/login, a JSON body {user, password}: the login of Crew's page.
func (a *auth) login(w http.ResponseWriter, r *http.Request) {
	var q struct{ User, Password string }
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := readJSON(r, &q); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	hash := a.hash()
	err := a.checkPassword(r, q.User, q.Password)
	if err == nil {
		err = a.signIn(w, r, hash)
	}
	if err != nil {
		st := err.(status)
		if st.code == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(int(a.wait(failKeys(r, q.User)...)/time.Second)+1))
		}
		writeErr(w, st.code, st)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// loginPage: what a browser not signed in gets: Crew's own page, which asks
// GET /api/login whether it is signed in and shows its login when it is not.
func loginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	web.ServePage(w, r, http.StatusUnauthorized)
}
