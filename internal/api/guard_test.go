package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/store/storetest"
)

// The page's door: the token in the link signs a browser in, on / alone, and any other lets nobody in; with no cookie of
// ours, or one of another's making, nothing of Crew is read or written; and signed in, only our own page writes.
func TestThePagesDoor(t *testing.T) {
	in := false
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { in = true }), "TOK", "127.0.0.1:7878", loadAuth(t.TempDir()))
	const own, strange, none = "crew-7878=TOK", "crew-7878=TOKEN", ""
	for _, c := range []struct {
		method, path, cookie string
		head                 [2]string
		code                 int
	}{
		{"GET", "/?t=TOK", none, [2]string{}, 303},
		{"GET", "/?t=tok", none, [2]string{}, 403},
		{"GET", "/?t=TOK1", none, [2]string{}, 403},
		{"GET", "/?t=TOK1", own, [2]string{}, 403},
		{"GET", "/r/1?t=TOK", none, [2]string{}, 401},
		{"GET", "/api/rooms?t=TOK", none, [2]string{}, 401},
		{"GET", "/", none, [2]string{}, 401},
		{"GET", "/", strange, [2]string{}, 401},
		{"GET", "/api/rooms", strange, [2]string{}, 401},
		{"GET", "/api/rooms", "crew-7878=", [2]string{}, 401},
		{"GET", "/api/rooms", "crew-7879=TOK", [2]string{}, 401},
		{"GET", "/api/rooms", "crew-s-7878=TOK", [2]string{}, 401},
		{"POST", "/api/send", none, [2]string{}, 401},
		{"GET", "/sw.js", none, [2]string{}, 200},
		{"GET", "/icon.png", none, [2]string{}, 200},
		{"GET", "/api/rooms", own, [2]string{}, 200},
		{"POST", "/api/send", own, [2]string{}, 200},
		{"GET", "/api/rooms", own, [2]string{"Sec-Fetch-Site", "same-origin"}, 200},
		{"GET", "/api/rooms", own, [2]string{"Sec-Fetch-Site", "none"}, 200},
		{"GET", "/api/rooms", own, [2]string{"Sec-Fetch-Site", "same-site"}, 403},
		{"GET", "/", own, [2]string{"Sec-Fetch-Site", "cross-site"}, 403},
		{"POST", "/api/send", own, [2]string{"Origin", "http://127.0.0.1:7878"}, 200},
		{"POST", "/api/send", own, [2]string{"Origin", "https://127.0.0.1:7878"}, 200},
		{"POST", "/api/send", own, [2]string{"Origin", "http://127.0.0.1:7879"}, 403},
		{"DELETE", "/api/send", own, [2]string{"Origin", "null"}, 403},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		r.RemoteAddr, r.Host = "127.0.0.1:1", "127.0.0.1:7878"
		if c.cookie != "" {
			r.Header.Set("Cookie", c.cookie)
		}
		if c.head[0] != "" {
			r.Header.Set(c.head[0], c.head[1])
		}
		w := httptest.NewRecorder()
		in = false
		h.ServeHTTP(w, r)
		if w.Code != c.code || in != (c.code == 200) || (len(w.Result().Cookies()) > 0) != (c.code == 303) {
			t.Errorf("%s %s, cookie %q, %v: %d, let in %v, cookies %v; want %d", c.method, c.path, c.cookie, c.head, w.Code, in, w.Result().Cookies(), c.code)
		}
	}
	// A link to a page opens it, from anywhere; to what the API gives or does, not.
	for path, want := range map[string]int{"/": 200, "/api/rooms": 403} {
		for _, method := range []string{"GET", "POST"} {
			r := httptest.NewRequest(method, path, nil)
			r.RemoteAddr, r.Host = "127.0.0.1:1", "127.0.0.1:7878"
			r.Header = http.Header{"Cookie": {own}, "Sec-Fetch-Site": {"cross-site"}, "Sec-Fetch-Mode": {"navigate"}}
			w := httptest.NewRecorder()
			if h.ServeHTTP(w, r); method == "GET" && w.Code != want || method == "POST" && w.Code != 403 {
				t.Errorf("a link elsewhere to %s %s: %d", method, path, w.Code)
			}
		}
	}
}

// The account's own name goes with its password; a hash cut or changed by hand is no password, and stops nothing.
func TestThePasswordIsTheAccounts(t *testing.T) {
	a := loadAuth(t.TempDir())
	if err := a.setPassword(" ", "correct horse", ""); err == nil {
		t.Error("an account with no name")
	}
	if err := a.setPassword("alice", "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/login", nil)
	for user, ok := range map[string]bool{"alice": true, " alice ": true, "bob": false, "": false, "Alice": false} {
		if err := a.checkPassword(r, user, "correct horse"); (err == nil) != ok {
			t.Errorf("the right password as %q: %v", user, err)
		}
	}
	f := strings.Split(a.acct.Hash, "$")
	for _, h := range []string{"", "$$$", strings.Join(f[:3], "$"), strings.Join(append(f[:4:4], "x"), "$"), "md5$" + strings.Join(f[1:], "$"), f[0] + "$x$" + f[2] + "$" + f[3],
		f[0] + "$0$" + f[2] + "$" + f[3], f[0] + "$-1$" + f[2] + "$" + f[3], f[0] + "$" + f[1] + "$!$" + f[3], f[0] + "$" + f[1] + "$" + f[2] + "$!", f[0] + "$" + f[1] + "$" + f[2] + "$"} {
		if checkHash(h, "correct horse") {
			t.Errorf("%q takes the password", h)
		}
	}
	if err := a.revoke("0123456789abcdef"); err == nil {
		t.Error("ended a session there is not")
	}
	if err := a.removePasskey("AAAA"); err == nil {
		t.Error("removed a passkey there is not")
	}
	old := a.challenge("get")
	a.challenges["get:"+old] = time.Now().Add(-challengeTTL - time.Second)
	if a.take("get", old) || a.take("get", "never given") {
		t.Error("a challenge past its time, or never given, was taken")
	}
}

// What an authenticator sends is a stranger's until its signature is checked: cut or bent anywhere it is refused, and
// panics nothing.
func TestPasskeyDataCutShort(t *testing.T) {
	a := newAuthenticator(t, -7)
	whole := a.data("localhost", flagUP|flagAT)
	d, err := parseAuthData(whole, "localhost")
	if err != nil || !slices.Equal(d.cred, a.id) || !slices.Equal(d.key, a.cose) {
		t.Fatalf("whole: %+v %v", d, err)
	}
	for n := range len(whole) {
		if _, err := parseAuthData(whole[:n:n], "localhost"); err == nil {
			t.Errorf("cut at %d of %d: taken", n, len(whole))
		}
	}
	for what, id := range map[string][]byte{"an empty id": {}, "a long id": make([]byte, 1024)} {
		b := &authenticator{id: id, cose: a.cose}
		if _, err := parseAuthData(b.data("localhost", flagUP|flagAT), "localhost"); err == nil {
			t.Errorf("%s: taken", what)
		}
	}
	n, x := make([]byte, 256), make([]byte, 32)
	n[0] = 1
	for what, key := range map[string][]byte{
		"nothing": nil, "no map": enc(1), "more after it": append(slices.Clone(a.cose), 1), "no point of the curve": enc(kv{1, 2, 3, -7, -1, 1, -2, x, -3, x}),
		"a short x": enc(kv{1, 2, 3, -7, -1, 1, -2, x[:31], -3, x}), "an unknown algorithm": enc(kv{1, 2, 3, -35, -1, 2, -2, x, -3, x}),
		"a short Ed25519 key": enc(kv{1, 1, 3, -8, -1, 6, -2, x[:31]}), "a small RSA key": enc(kv{1, 3, 3, -257, -1, n[:128], -2, []byte{1, 0, 1}}),
		"RSA's exponent 1": enc(kv{1, 3, 3, -257, -1, n, -2, []byte{1}}), "an even one": enc(kv{1, 3, 3, -257, -1, n, -2, []byte{1, 0, 0}}), "none": enc(kv{1, 3, 3, -257, -1, n, -2, []byte{}}),
	} {
		if k, _, err := coseKey(key); err == nil {
			t.Errorf("%s: %v", what, k)
		}
	}
	if _, _, err := coseKey(enc(kv{1, 3, 3, -257, -1, n, -2, []byte{1, 0, 1}})); err != nil {
		t.Errorf("an RSA key: %v", err)
	}
}

// A link opens what it was made for: one to read lets no one's Crew join, an invite reads nothing, either only in its
// time; a room's link gives that room's files and people alone, a folder's those of its rooms too, and no others'.
func TestALinkIsForWhatItWasMade(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	say := func(room, as string) (file string) {
		ref, err := blob.Put(d.Dir, "a.txt", strings.NewReader(room), "")
		if err != nil {
			t.Fatal(err)
		}
		d.Store.Join(as)
		storetest.MustPost(t, d.Store, as, room, "msg", fold.MsgBody{Text: room, Files: []blob.FileRef{ref}})
		if _, err := fold.SetPerson(d.Dir, as, nil, &as, nil, nil); err != nil {
			t.Fatal(err)
		}
		d.busy.Set(as, time.Minute)
		return "/api/blob/" + blob.File(ref.Sha, ref.Name)
	}
	epic, sub, pay := say("epic", "ann"), say("sub", "ben"), say("payroll", "cay")
	storetest.MustPost(t, d.Store, "", "sub", "card", fold.CardBody{Fields: map[string]string{"folder": "epic"}})
	link := func(room, kind string) (token string) {
		var out struct{ Urls []string }
		if err := c.Post("/api/share", map[string]any{"room": room, kind: true}, &out); err != nil || len(out.Urls) == 0 {
			t.Fatalf("share: %v", err)
		}
		if kind == "invite" {
			code, err := peer.ParseInvite(out.Urls[0])
			if err != nil {
				t.Fatal(err)
			}
			return code.Token
		}
		return out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	}
	one, tree, invite := link("epic", "read"), link("epic", "tree"), link("epic", "invite")
	at := "http://" + d.shareAddr
	for token, want := range map[string][3]int{one: {200, 404, 404}, tree: {200, 200, 404}, invite: {404, 404, 404}} {
		for i, f := range []string{epic, sub, pay} {
			if code, _ := httpGet(t, at+"/s/"+token+f); code != want[i] {
				t.Errorf("link %v, file %d: %d", want, i, code)
			}
		}
		for _, path := range []string{"/api/people", "/api/busy"} {
			_, b := httpGet(t, at+"/s/"+token+path)
			for i, who := range []string{"ann", "ben", "cay"} {
				if strings.Contains(b, `"`+who+`"`) != (want[i] == 200) {
					t.Errorf("link %v, %s, %s: %s", want, path, who, b)
				}
			}
		}
	}
	guest := storetest.Open(t, t.TempDir())
	ada, _ := guest.Join("ada")
	join := func(token string) int {
		b, _ := json.Marshal(peer.Guest{Pub: guest.OwnerKey(), Name: "carol", Agent: ada, AgentName: "ada"})
		resp, err := http.Post(at+"/i/"+token+"/join", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, token := range []string{one, tree, "none"} {
		if code := join(token); code != 404 || d.peers.HasGuests() {
			t.Errorf("another person's Crew came in by a link to read: %d", code)
		}
	}
	other := link("payroll", "read")
	if n, err := d.stopShares("payroll", true); n != 0 || err != nil {
		t.Errorf("stopped %d invites of a room with none: %v", n, err)
	}
	if n, err := d.stopShares("epic", false); n != 2 || err != nil {
		t.Errorf("stopped %d links: %v", n, err)
	}
	for token, want := range map[string]int{one: 404, tree: 404, other: 200} {
		if code, _ := httpGet(t, at+"/s/"+token); code != want {
			t.Errorf("after the room's links were stopped: %d, want %d", code, want)
		}
	}
	d.shareMu.Lock()
	for i := range d.shares {
		d.shares[i].Until = time.Now().UnixMilli() - 1
	}
	d.shareMu.Unlock()
	if code, _ := httpGet(t, at+"/s/"+other); code != 404 {
		t.Errorf("a link past its time: %d", code)
	}
	if code := join(invite); code != 404 {
		t.Errorf("an invite past its time: %d", code)
	}
}
