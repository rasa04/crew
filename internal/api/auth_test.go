package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
	"github.com/rasa04/crew/web"
)

func TestOnlyNearSourcesAreServed(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:1": true, "[::1]:1": true, "10.1.2.3:1": true, "172.16.0.1:1": true, "172.31.255.255:1": true, "172.32.0.1:1": false,
		"192.168.1.5:1": true, "192.169.0.1:1": false, "100.64.0.1:1": true, "100.127.255.1:1": true, "100.128.0.1:1": false,
		"8.8.8.8:1": false, "[fd7a:115c:a1e0::1]:1": true, "[fd12:3456::1]:1": true, "[2001:db8::1]:1": false, "[::ffff:192.168.1.5]:1": true,
		"[fe80::cc5:6c7e:5df2:80ed%en0]:1": true, "[fe80::1]:1": true, "[fec0::1%en0]:1": false,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = addr
		if got := isNear(clientIP(r)); got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}
	// 100.64.0.0/10 is a carrier's too: the tailnet's when it came in on a tunnel, or through tailscale serve.
	tunnel := ""
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		as, _ := i.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && i.Flags&net.FlagPointToPoint != 0 && tunnel == "" {
				tunnel = net.JoinHostPort(n.IP.String(), "7878")
			}
		}
	}
	for _, c := range []struct {
		remote, xff, local string
		want               bool
	}{
		{"100.100.1.1:1", "", "", false}, {"100.100.1.1:1", "", "100.100.1.2:7878", false}, {"100.100.1.1:1", "", "127.0.0.1:7878", false},
		{"127.0.0.1:1", "100.101.102.103", "127.0.0.1:7878", true}, {"192.168.1.5:1", "", "", true}, {"100.100.1.1:1", "", tunnel, tunnel != ""},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if r.RemoteAddr = c.remote; c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if la, err := net.ResolveTCPAddr("tcp", c.local); c.local != "" && err == nil {
			r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, la))
		}
		if got := nearRequest(r); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
	// Behind a proxy on this machine (tailscale serve, a funnel): whom it was forwarded for.
	for xff, want := range map[string]bool{"100.101.102.103": true, "8.8.8.8": false, "10.0.0.1, 8.8.8.8": false, "8.8.8.8, 192.168.0.2": true,
		"10.0.0.1\n8.8.8.8": false, "8.8.8.8\n192.168.0.2": true, // a proxy that adds a line of its own (HAProxy) leaves the client's first
		"8.8.8.8:4431": false, "192.168.0.2:4431": true, "unknown": false} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "127.0.0.1:1"
		r.Header["X-Forwarded-For"] = strings.Split(xff, "\n")
		if got := isNear(clientIP(r)); got != want {
			t.Errorf("forwarded for %s: %v, want %v", xff, got, want)
		}
	}
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), "TOK", "[::]:7878", loadAuth(t.TempDir()))
	r := httptest.NewRequest("GET", "/?t=TOK", nil)
	r.RemoteAddr, r.Host = "8.8.8.8:1", "localhost:7878"
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, r); w.Code != http.StatusForbidden {
		t.Errorf("a token from afar: %d", w.Code)
	}
}

// A token file left blank (echo > ui.token) gets a new token: an empty one would let in any cookie with nothing in it.
func TestBlankTokenIsNoToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ui.token")
	os.WriteFile(path, []byte("\n"), 0o600)
	tok, err := uiToken(dir)
	if b, _ := os.ReadFile(path); err != nil || len(tok) < 20 || string(b) != tok {
		t.Fatalf("the token %q, %v; the file %q", tok, err, b)
	}
	if again, _ := uiToken(dir); again != tok {
		t.Fatalf("the next start made another: %q", again)
	}
}

func TestUIHosts(t *testing.T) {
	t.Setenv("CREW_UI_HOSTS", "Mac.tail1.ts.net")
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), "TOK", "[::]:7878", loadAuth(t.TempDir()))
	want := map[string]int{"localhost:7878": http.StatusSeeOther, "127.0.0.1:7878": http.StatusSeeOther, "[::1]:7878": http.StatusSeeOther,
		localName() + ":7878": http.StatusSeeOther, "mac.tail1.ts.net": http.StatusSeeOther,
		"evil.example:7878": http.StatusForbidden, "203.0.113.9:7878": http.StatusForbidden, "localhost:7879": http.StatusForbidden, "mac.tail1.ts.net.evil.com": http.StatusForbidden}
	for _, ip := range ifaceAddrs() {
		want[net.JoinHostPort(ip.String(), "7878")] = http.StatusSeeOther
	}
	for host, code := range want {
		r := httptest.NewRequest("GET", "/?t=TOK", nil)
		r.RemoteAddr, r.Host = "192.168.1.9:1", host
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != code {
			t.Errorf("host %s: %d, want %d", host, w.Code, code)
		}
	}
	urls := strings.Join(uiURLs("[::]:7878"), " ")
	if !strings.Contains(urls, "http://"+localName()+":7878") || !strings.Contains(urls, "https://mac.tail1.ts.net") || strings.Contains(urls, "127.0.0.1") {
		t.Errorf("addresses on every interface: %s", urls)
	}
	if got := strings.Join(uiURLs("127.0.0.1:7878"), " "); got != "https://mac.tail1.ts.net" {
		t.Errorf("addresses on loopback: %s", got)
	}
}

func TestPasswordHash(t *testing.T) {
	if realIter != 600_000 {
		t.Errorf("the daemon hashes with %d iterations", realIter)
	}
	h := hashPassword("correct horse")
	f := strings.Split(h, "$")
	if len(f) != 4 || f[0] != "pbkdf2-sha256" || f[1] != strconv.Itoa(hashIter) || len(f[2]) != 22 { // 16 bytes in unpadded base64
		t.Fatalf("hash %s", h)
	}
	if !checkHash(h, "correct horse") || checkHash(h, "correct horsE") || checkHash("", "") || h == hashPassword("correct horse") {
		t.Fatal("the hash checks wrong, or the salt is not random")
	}
}

// Letters are counted, as the page says and counts them, not their bytes: a Cyrillic one is two.
func TestLengthsAreInLetters(t *testing.T) {
	a := loadAuth(t.TempDir())
	for _, c := range []struct {
		user, password string
		ok             bool
	}{
		{"алиса", "пара", false}, {"алиса", "семьбук", false}, {"алиса", "восемьбу", true},
		{strings.Repeat("ж", 64), "correct horse", true}, {strings.Repeat("ж", 65), "correct horse", false},
	} {
		if err := a.setPassword(c.user, c.password, ""); (err == nil) != c.ok {
			t.Errorf("%s, %s: %v", c.user, c.password, err)
		}
	}
	if got := trim(strings.Repeat("Ключ", 20), 64); got != strings.Repeat("Ключ", 16) { // a passkey's name
		t.Errorf("cut to %q", got)
	}
}

func TestLoginDelays(t *testing.T) {
	for n, want := range map[int]time.Duration{0: 0, 4: 0, 5: time.Second, 6: 2 * time.Second, 10: 32 * time.Second, 15: 15 * time.Minute, 1000: 15 * time.Minute} {
		if got := delay(n); got != want {
			t.Errorf("delay(%d) = %s, want %s", n, got, want)
		}
	}
	d, c := startTest(t)
	if err := c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil); err != nil {
		t.Fatal(err)
	}
	ui := uiClient(t, d)
	login := func(user, pass, from string) *http.Response {
		return ui.do("POST", "/api/login", map[string]string{"user": user, "password": pass}, nil, "X-Forwarded-For", from)
	}
	var bodies []string
	for i := range 5 {
		r := login([]string{"alice", "bob"}[i%2], "wrong", "192.168.1.2")
		b, _ := io.ReadAll(r.Body)
		if bodies = append(bodies, string(b)); r.StatusCode != http.StatusUnauthorized || string(b) != bodies[0] {
			t.Fatalf("failure %d: %d %s", i, r.StatusCode, b)
		}
	}
	if r := login("alice", "correct horse", "192.168.1.2"); r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("the right password from an address past five failures: %d", r.StatusCode)
	}
	for i := range 3 { // alice's own count reaches five from other addresses
		login("alice", "wrong", "10.0.0."+string(rune('5'+i)))
	}
	if r := login("alice", "correct horse", "10.0.0.9"); r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a username past five failures, from a fresh address: %d", r.StatusCode)
	}
	if r := login("carol", "wrong", "10.0.0.10"); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("another username from another address waits too: %d", r.StatusCode)
	}
	d.auth.mu.Lock()
	for _, f := range d.auth.fails {
		f.at = f.at.Add(-time.Hour) // the waits are over
	}
	d.auth.mu.Unlock()
	if r := login("alice", "correct horse", "192.168.1.2"); r.StatusCode != http.StatusOK {
		t.Fatalf("after the wait: %d", r.StatusCode)
	}
	if w := d.auth.wait(failKeys(httptest.NewRequest("GET", "/", nil), "alice")...); w != 0 {
		t.Fatalf("a success leaves a wait of %s", w)
	}
}

// Guesses sent at once are checked one by one: no more reach the hash than the free tries.
func TestParallelGuessesWait(t *testing.T) {
	iterations(t, realIter/10) // long enough for the guesses to overlap
	a := loadAuth(t.TempDir())
	if err := a.setPassword("alice", "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() { a.checkPassword(httptest.NewRequest("POST", "/api/login", nil), "alice", "wrong") })
	}
	wg.Wait()
	for k, f := range a.fails {
		if f.n > 5 {
			t.Errorf("%s: %d guesses checked", k, f.n)
		}
	}
	if k := failKeys(httptest.NewRequest("GET", "/", nil), strings.Repeat("Ж", 1<<14))[1]; utf8.RuneCountInString(k) > len("user:")+64 {
		t.Errorf("a long username's key: %d bytes", len(k))
	}
}

func TestSessions(t *testing.T) {
	d, c := startTest(t)
	ui := uiClient(t, d)
	r := ui.do("GET", "/", nil, nil)
	if b, _ := io.ReadAll(r.Body); r.StatusCode != http.StatusUnauthorized || !bytes.Equal(b, web.Page) {
		t.Fatalf("signed out: %d, not Crew's page", r.StatusCode)
	}
	if b := read(ui.do("GET", "/api/login", nil, nil)); b != `{"in":false,"set":false}`+"\n" {
		t.Fatalf("signed out, no account: %s", b)
	}
	if r := ui.do("GET", "/fonts/onest-latin-wght-normal.woff2", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("the login's typeface, signed out: %d", r.StatusCode)
	}
	if r := ui.do("POST", "/api/login", map[string]string{"user": "alice", "password": "whatever1"}, nil); r.StatusCode != http.StatusConflict {
		t.Fatalf("a login with no account: %d", r.StatusCode)
	}
	if err := c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, h := range [][2]string{{"Origin", "http://evil.example"}, {"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}} {
		if r := ui.do("POST", "/api/login", map[string]string{"user": "alice", "password": "correct horse"}, nil, h[0], h[1]); r.StatusCode != http.StatusForbidden {
			t.Errorf("a login with %s %s: %d", h[0], h[1], r.StatusCode)
		}
	}
	a := ui.login("alice", "correct horse")
	if !a.HttpOnly || a.SameSite != http.SameSiteStrictMode || a.Secure || a.MaxAge != 30*24*3600 || a.Name != d.auth.cookie || !strings.HasPrefix(a.Name, "crew-s-") {
		t.Fatalf("the session cookie: %+v", a)
	}
	r = ui.do("POST", "/api/login", map[string]string{"user": "alice", "password": "correct horse"}, nil, "X-Forwarded-Proto", "https")
	s2 := r.Cookies()[0]
	if !s2.Secure {
		t.Fatal("a session over https without Secure")
	}
	if b := read(ui.do("GET", "/api/login", nil, a)); b != `{"in":true,"set":true}`+"\n" {
		t.Fatalf("signed in: %s", b)
	}
	if r := ui.do("GET", "/api/rooms", nil, a); r.StatusCode != http.StatusOK {
		t.Fatalf("signed in by a session: %d", r.StatusCode)
	}
	var acct struct {
		User     string
		Sessions []sessionView
	}
	json.NewDecoder(ui.do("GET", "/api/account", nil, a).Body).Decode(&acct)
	if acct.User != "alice" || len(acct.Sessions) != 2 || !acct.Sessions[0].Current || acct.Sessions[1].Current || acct.Sessions[0].Addr != "127.0.0.1" {
		t.Fatalf("the account: %+v", acct)
	}
	b, _ := os.ReadFile(d.auth.path)
	if fi, _ := os.Stat(d.auth.path); fi.Mode().Perm() != 0o600 || strings.Contains(string(b), a.Value) || strings.Contains(string(b), "correct horse") {
		t.Fatalf("auth.json %v holds a secret: %s", fi.Mode(), b)
	}
	if r := ui.do("GET", "/manifest.webmanifest", nil, a); !strings.Contains(read(r), `"start_url":"/"`) {
		t.Fatal("the manifest gave a session the token")
	}
	// Sliding: a session in use is seen again; one unused for 30 days is over.
	d.auth.mu.Lock()
	d.auth.acct.Sessions[0].Seen = time.Now().Add(-time.Hour).UnixMilli()
	d.auth.mu.Unlock()
	if r := ui.do("GET", "/api/rooms", nil, a); r.StatusCode != http.StatusOK || len(r.Cookies()) != 1 || r.Cookies()[0].MaxAge != 30*24*3600 {
		t.Fatalf("an hour on: %d %v", r.StatusCode, r.Cookies())
	}
	d.auth.mu.Lock()
	seen := d.auth.acct.Sessions[0].Seen
	d.auth.acct.Sessions[1].Seen = time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	d.auth.mu.Unlock()
	if time.Since(time.UnixMilli(seen)) > time.Minute {
		t.Fatal("the session was not seen again")
	}
	if r := ui.do("GET", "/api/rooms", nil, s2); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a session unused for 31 days: %d", r.StatusCode)
	}
	if r := ui.do("POST", "/api/logout", nil, a); r.StatusCode != http.StatusOK {
		t.Fatalf("logout: %d", r.StatusCode)
	}
	if r := ui.do("GET", "/api/rooms", nil, a); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after logout: %d", r.StatusCode)
	}
	if d.auth.mu.Lock(); len(d.auth.acct.Sessions) != 0 {
		t.Errorf("sessions left: %+v", d.auth.acct.Sessions)
	}
	d.auth.mu.Unlock()

	// A file Crew could not read at its start stays as it was: signing out of a session it does not know writes nothing.
	if err := os.WriteFile(d.auth.path, []byte("as it was"), 0o600); err != nil {
		t.Fatal(err)
	}
	ui.do("POST", "/api/logout", nil, a)
	if b, _ := os.ReadFile(d.auth.path); string(b) != "as it was" {
		t.Errorf("a sign-out of no session wrote auth.json: %s", b)
	}
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	d, c := startTest(t)
	if err := c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil); err != nil {
		t.Fatal(err)
	}
	ui := uiClient(t, d)
	a, b, x := ui.login("alice", "correct horse"), ui.login("alice", "correct horse"), ui.login("alice", "correct horse")
	var acct struct{ Sessions []sessionView }
	json.NewDecoder(ui.do("GET", "/api/account", nil, x).Body).Decode(&acct)
	if r := ui.do("POST", "/api/account/revoke", map[string]string{"id": acct.Sessions[2].ID}, a); r.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", r.StatusCode)
	}
	if r := ui.do("GET", "/api/rooms", nil, x); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a revoked session: %d", r.StatusCode)
	}
	if r := ui.do("POST", "/api/account", map[string]string{"user": "alice", "password": "battery staple", "old": "wrong"}, a); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a change without the current password: %d", r.StatusCode)
	}
	if r := ui.do("POST", "/api/account", map[string]string{"user": "alice", "password": "battery staple", "old": "correct horse"}, a); r.StatusCode != http.StatusOK {
		t.Fatalf("a change from the page: %d", r.StatusCode)
	}
	if ui.do("GET", "/api/rooms", nil, a).StatusCode != http.StatusOK || ui.do("GET", "/api/rooms", nil, b).StatusCode != http.StatusUnauthorized {
		t.Fatal("the change kept another session, or ended its own")
	}
	if err := c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil); err != nil {
		t.Fatal(err)
	}
	if ui.do("GET", "/api/rooms", nil, a).StatusCode != http.StatusUnauthorized {
		t.Fatal("crew password kept a session")
	}
	if r := ui.do("POST", "/api/login", map[string]string{"user": "alice", "password": "battery staple"}, nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the old password: %d", r.StatusCode)
	}
}

// A page left open on a lost phone hears nothing once its session is ended there: its stream is no way around it.
func TestEndedSessionEndsItsStream(t *testing.T) {
	d, c := startTest(t)
	c.Write("", "r1", "msg", map[string]string{"text": "before"})
	c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil)
	ui := uiClient(t, d)
	for how, end := range map[string]func(s *http.Cookie){
		"logout": func(s *http.Cookie) { ui.do("POST", "/api/logout", nil, s) },
		"revoke": func(s *http.Cookie) {
			ui.do("POST", "/api/account/revoke", map[string]string{"id": sessionHash(s.Value)[:16]}, ui.login("alice", "correct horse"))
		},
		"password": func(*http.Cookie) {
			c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil)
		},
	} {
		s := ui.login("alice", "correct horse")
		br := bufio.NewReader(ui.do("GET", "/api/watch", nil, s).Body)
		c.Write("", "r1", "msg", map[string]string{"text": "while signed in"})
		for line := ""; !strings.Contains(line, "while signed in"); {
			var err error
			if line, err = br.ReadString('\n'); err != nil {
				t.Fatalf("%s: the stream of a live session: %v", how, err)
			}
		}
		end(s)
		c.Write("", "r1", "msg", map[string]string{"text": "after"})
		over := make(chan string, 1)
		go func() { b, _ := io.ReadAll(br); over <- string(b) }()
		select {
		case rest := <-over:
			if strings.Contains(rest, "after") {
				t.Errorf("%s: the stream went on: %s", how, rest)
			}
		case <-time.After(20 * time.Second):
			t.Errorf("%s: the stream is still open", how)
		}
	}
}

// A login with the old password, checked while the human changes it, opens no session: the change just ended them all.
func TestLoginUnderAPasswordChange(t *testing.T) {
	a := loadAuth(t.TempDir())
	a.setPassword("alice", "correct horse", "")
	r := httptest.NewRequest("POST", "/api/login", nil)
	hash := a.hash()
	if err := a.checkPassword(r, "alice", "correct horse"); err != nil {
		t.Fatal(err)
	}
	a.setPassword("alice", "another horse", "")
	if err := a.signIn(httptest.NewRecorder(), r, hash); err == nil || len(a.acct.Sessions) != 0 {
		t.Fatalf("signed in by the old password: %v", a.acct.Sessions)
	}
}

// A full disk: a password changed, a session ended or a link stopped in memory alone would be back as it was once Crew
// restarts, so the human hears of it.
func TestKeepingSomeoneOutNotWritten(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	storetest.MustPost(t, d.Store, "", "Work", "msg", fold.MsgBody{Text: "hi"})
	ui := uiClient(t, d)
	c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil)
	me, lost := ui.login("alice", "correct horse"), ui.login("alice", "correct horse")
	if _, _, err := d.share("Work", time.Hour, false, false, false); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"auth.json", "shares.json"} { // a directory in its place: nothing is written over it
		p := filepath.Join(d.Dir, f)
		os.Remove(p)
		os.MkdirAll(filepath.Join(p, "x"), 0o700)
	}
	for _, q := range []struct {
		path string
		body any
	}{
		{"/api/account/revoke", map[string]string{"id": sessionHash(lost.Value)[:16]}},
		{"/api/account", map[string]string{"user": "alice", "password": "another horse", "old": "correct horse"}},
		{"/api/share", map[string]any{"room": "Work", "stop": true}},
	} {
		if r := ui.do("POST", q.path, q.body, me); r.StatusCode == http.StatusOK || !strings.Contains(read(r), "until Crew restarts") {
			t.Errorf("%s: %d, no word that it was not written", q.path, r.StatusCode)
		}
	}
	if r := ui.do("POST", "/api/share", map[string]any{"room": "Work"}, me); r.StatusCode == http.StatusOK || !strings.Contains(read(r), "no link") {
		t.Errorf("a link not written: %d, it would be gone once Crew restarts", r.StatusCode)
	}
	if r := ui.do("GET", "/api/account", nil, lost); r.StatusCode != http.StatusUnauthorized || len(d.liveShares(false)) != 0 {
		t.Errorf("the lost session got %d, %d links live: not written, it still holds now", r.StatusCode, len(d.liveShares(false)))
	}
}

// A lost phone's session ended, its notifications end with it: they name who waits and in which room. The other devices' go on.
func TestEndedSessionEndsItsNotifications(t *testing.T) {
	d, c := startTest(t)
	f := newFakePush(t)
	d.push.mu.Lock()
	d.push.hc = f.srv.Client()
	d.push.mu.Unlock()
	d.push.publicKey()
	c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil)
	ui := uiClient(t, d)
	token, _ := uiToken(d.Dir)
	on := func(name string, cookie *http.Cookie) {
		s := f.sub()
		s.Endpoint += name
		if r := ui.do("POST", "/api/push", s, cookie); r.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", name, r.StatusCode, read(r))
		}
	}
	on("token", &http.Cookie{Name: "crew-" + d.uiAddr[strings.LastIndex(d.uiAddr, ":")+1:], Value: token})
	other := ui.login("alice", "correct horse")
	on("other", other)
	left := func() string {
		d.push.mu.Lock()
		defer d.push.mu.Unlock()
		var out []string
		for _, s := range d.push.subs {
			out = append(out, strings.TrimPrefix(s.Endpoint, f.sub().Endpoint))
		}
		return strings.Join(out, " ")
	}
	for how, end := range map[string]func(s *http.Cookie){
		"logout": func(s *http.Cookie) { ui.do("POST", "/api/logout", nil, s) },
		"revoke": func(s *http.Cookie) {
			ui.do("POST", "/api/account/revoke", map[string]string{"id": sessionHash(s.Value)[:16]}, other)
		},
		"password": func(*http.Cookie) {
			ui.do("POST", "/api/account", map[string]string{"user": "alice", "password": "correct horse", "old": "correct horse"}, other)
		},
	} {
		s := ui.login("alice", "correct horse")
		if on(how, s); left() != "token other "+how {
			t.Fatalf("%s: turned on: %s", how, left())
		}
		if end(s); left() != "token other" {
			t.Errorf("%s: still sent to: %s", how, left())
		}
	}
}

// Cookies ignore the port: the share listener sees the session's, and gives nothing for it.
func TestSessionCookieGivesNothingOnTheShareListener(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.Write("", "r1", "msg", map[string]string{"text": "hi"})
	link := shareLink(t, d, c, "r1")
	if err := c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil); err != nil {
		t.Fatal(err)
	}
	s := uiClient(t, d).login("alice", "correct horse")
	for _, path := range []string{"/", "/api/rooms", "/api/account", "/api/room?name=r1", "/s/x/api/room"} {
		req, _ := http.NewRequest("GET", "http://"+d.shareAddr+path, nil)
		req.AddCookie(s)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s on the share listener with a session: %d", path, resp.StatusCode)
		}
	}
	if code, _ := httpGet(t, link+"/api/room"); code != http.StatusOK {
		t.Errorf("the link itself: %d", code)
	}
}

type uiTest struct {
	t    *testing.T
	base string
}

func uiClient(t *testing.T, d *Daemon) uiTest { return uiTest{t, "http://" + d.uiAddr} }

// do sends a request as the page does; kv: header names and values.
func (u uiTest) do(method, path string, body any, cookie *http.Cookie, kv ...string) *http.Response {
	u.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, u.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(kv); i += 2 {
		req.Header.Set(kv[i], kv[i+1])
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		u.t.Fatal(err)
	}
	u.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (u uiTest) login(user, pass string) *http.Cookie {
	u.t.Helper()
	r := u.do("POST", "/api/login", map[string]string{"user": user, "password": pass}, nil)
	if r.StatusCode != http.StatusOK || len(r.Cookies()) != 1 {
		u.t.Fatalf("login: %d %v", r.StatusCode, r.Cookies())
	}
	return r.Cookies()[0]
}

func read(r *http.Response) string { b, _ := io.ReadAll(r.Body); return string(b) }
