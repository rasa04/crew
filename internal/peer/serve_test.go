package peer

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// signedReq: a request as key signs it; change alters it after that.
func signedReq(key ed25519.PrivateKey, method, uri, body string, change func(*http.Request)) *http.Request {
	r := httptest.NewRequest(method, uri, strings.NewReader(body))
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	r.Header.Set("Crew-Key", hex.EncodeToString(key.Public().(ed25519.PublicKey)))
	r.Header.Set("Crew-Time", ts)
	r.Header.Set("Crew-Sig", hex.EncodeToString(ed25519.Sign(key, requestDigest(method, uri, ts, []byte(body)))))
	if change != nil {
		change(r)
	}
	return r
}

// The peers' door opens to a key let in, for the request it signed, while that is fresh: not to a stranger, and not to
// one who overheard a request and changes it, plays it later or signs it themselves.
func TestPeersDoor(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	_, other, _ := ed25519.GenerateKey(nil)
	let := hex.EncodeToString(pub)
	var in []byte
	door := peerAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := new(bytes.Buffer)
		b.ReadFrom(r.Body)
		in = append([]byte(r.Context().Value(peerKey{}).(string)[:8]+" "), b.Bytes()...)
	}), func(k string) (*scope, bool) { return nil, k == let || k == "ab" })
	sig := func(h http.Header, by ed25519.PrivateKey, ts string) {
		h.Set("Crew-Time", ts)
		h.Set("Crew-Sig", hex.EncodeToString(ed25519.Sign(by, requestDigest("POST", "/peer/push?a=1", ts, []byte("words")))))
	}
	ms := func(d time.Duration) string { return strconv.FormatInt(time.Now().Add(d).UnixMilli(), 10) }
	for _, c := range []struct {
		what   string
		key    ed25519.PrivateKey
		change func(*http.Request)
		ok     bool
	}{
		{"as signed", key, nil, true},
		{"a stranger's", other, nil, false},
		{"another's under a known key", other, func(r *http.Request) { r.Header.Set("Crew-Key", let) }, false},
		{"a key of a wrong length", key, func(r *http.Request) { r.Header.Set("Crew-Key", "ab") }, false},
		{"no key", key, func(r *http.Request) { r.Header.Del("Crew-Key") }, false},
		{"no signature", key, func(r *http.Request) { r.Header.Del("Crew-Sig") }, false},
		{"a cut signature", key, func(r *http.Request) { r.Header.Set("Crew-Sig", r.Header.Get("Crew-Sig")[:126]) }, false},
		{"another method", key, func(r *http.Request) { r.Method = "PUT" }, false},
		{"another path", key, func(r *http.Request) { r.URL.Path = "/peer/people" }, false},
		{"another query", key, func(r *http.Request) { r.URL.RawQuery = "a=2" }, false},
		{"another body", key, func(r *http.Request) { r.Body = http.NoBody }, false},
		{"another time", key, func(r *http.Request) { r.Header.Set("Crew-Time", ms(time.Second)) }, false},
		{"no time", key, func(r *http.Request) { r.Header.Del("Crew-Time") }, false},
		{"signed a minute ago", key, func(r *http.Request) { sig(r.Header, key, ms(-time.Minute)) }, true},
		{"played again later", key, func(r *http.Request) { sig(r.Header, key, ms(-3*time.Minute)) }, false},
		{"signed ahead of time", key, func(r *http.Request) { sig(r.Header, key, ms(3*time.Minute)) }, false},
	} {
		in = nil
		w := httptest.NewRecorder()
		door.ServeHTTP(w, signedReq(c.key, "POST", "/peer/push?a=1", "words", c.change))
		if c.ok && (w.Code != http.StatusOK || string(in) != let[:8]+" words") || !c.ok && (w.Code != http.StatusForbidden || in != nil) {
			t.Errorf("%s: %d %s, in: %q", c.what, w.Code, strings.TrimSpace(w.Body.String()), in)
		}
	}
	w := httptest.NewRecorder()
	in = nil
	if door.ServeHTTP(w, signedReq(key, "PUT", "/peer/blob/x", strings.Repeat("x", store.MaxPeerBody+1), nil)); w.Code != http.StatusRequestEntityTooLarge || in != nil {
		t.Errorf("a body past the limit: %d", w.Code)
	}
}

// A guest reaches the room they were let into, and no other: not its entries, its files or its heads, by asking for
// them by name; and brings there their own words and their agent's, no one else's.
func TestGuestReachesOneRoom(t *testing.T) {
	hDir, gDir := t.TempDir(), t.TempDir()
	h, g := storetest.Open(t, hDir), storetest.Open(t, gDir)
	put := func(room, text string) string {
		ref, err := blob.Put(hDir, text+".txt", strings.NewReader(text), "")
		if err != nil {
			t.Fatal(err)
		}
		storetest.MustPost(t, h, "", room, "msg", fold.MsgBody{Text: text, Files: []blob.FileRef{ref}})
		return blob.File(ref.Sha, ref.Name)
	}
	open, secret := put("open", "hello"), put("secret", "salary")
	ada, err := g.Join("ada")
	if err != nil {
		t.Fatal(err)
	}
	n := New(h, hDir)
	n.guests = []Guest{{Pub: g.OwnerKey(), Room: "open", Agent: ada}}
	door := n.GuestHandler()
	ask := func(method, uri, body string) (int, string) {
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		r := httptest.NewRequest(method, uri, strings.NewReader(body))
		pub, sig := g.Sign(requestDigest(method, uri, ts, []byte(body)))
		r.Header.Set("Crew-Key", pub)
		r.Header.Set("Crew-Time", ts)
		r.Header.Set("Crew-Sig", hex.EncodeToString(sig))
		w := httptest.NewRecorder()
		door.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	var heads struct{ Heads map[string]map[string]uint64 }
	_, b := ask("GET", "/peer/heads", "")
	if json.Unmarshal([]byte(b), &heads); len(heads.Heads) != 1 || heads.Heads[journal.RoomID("open")] == nil {
		t.Errorf("the heads: %s", b)
	}
	feed := func(room string) string {
		_, b := ask("GET", "/peer/feed?after=0&author="+h.OwnerKey()+"&room="+journal.RoomID(room), "")
		return b
	}
	if o, s := feed("open"), feed("secret"); !strings.Contains(o, "hello") || s != "" {
		t.Errorf("the feeds: %q, and of the other room %q", o, s)
	}
	for f, want := range map[string]int{open: 200, secret: 404, "..%2fui.token": 400} {
		if code, b := ask("GET", "/peer/blob/"+f, ""); code != want {
			t.Errorf("the file %s: %d %s", f, code, b)
		}
	}
	if code, _ := ask("PUT", "/peer/blob/..%2fx", "x"); code != 400 {
		t.Errorf("a file put outside the folder: %d", code)
	}
	if code, b := ask("PUT", "/peer/blob/"+secret, "not it"); code != 400 {
		t.Errorf("a file under another's name: %d %s", code, b)
	}
	if code, _ := ask("POST", "/peer/people", "{}"); code != http.StatusForbidden {
		t.Errorf("the people: %d", code)
	}

	// What a guest pushes.
	storetest.MustPost(t, g, "", "open", "msg", fold.MsgBody{Text: "mine"})
	storetest.MustPost(t, g, "ada", "open", "msg", fold.MsgBody{Text: "my agent's"})
	storetest.MustPost(t, g, "", "secret", "msg", fold.MsgBody{Text: "let me in"})
	g.Join("eve")
	storetest.MustPost(t, g, "eve", "open", "msg", fold.MsgBody{Text: "an agent not let in"})
	_, b = ask("POST", "/peer/push", string(bytes.Join(storetest.Lines(g), []byte{'\n'})))
	if !strings.Contains(b, "outside the guest's room") {
		t.Errorf("the push: %s", b)
	}
	var got []string
	for _, l := range storetest.Lines(h) {
		st, e, _ := journal.Decode(l)
		var m fold.MsgBody
		if e.Kind == "msg" && e.Author != h.OwnerKey() && st.Signed(e.Author) && json.Unmarshal(e.Body, &m) == nil {
			got = append(got, m.Text)
		}
	}
	slices.Sort(got)
	if want := []string{"mine", "my agent's"}; !slices.Equal(got, want) {
		t.Errorf("the guest brought %q, want %q", got, want)
	}

	n.guests = nil
	if code, _ := ask("GET", "/peer/heads", ""); code != http.StatusForbidden {
		t.Errorf("let out, the guest still gets in: %d", code)
	}
}
