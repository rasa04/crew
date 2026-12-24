package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
)

// decryptPush is the device's side of RFC 8291, for the tests.
func decryptPush(body []byte, ua *ecdh.PrivateKey, auth []byte) ([]byte, error) {
	if len(body) < 21 || len(body) < 21+int(body[20]) {
		return nil, errors.New("short header")
	}
	salt, rs, asPub, ct := body[:16], binary.BigEndian.Uint32(body[16:20]), body[21:21+int(body[20])], body[21+int(body[20]):]
	if rs != 4096 || len(ct) > int(rs) {
		return nil, errors.New("one record of 4096")
	}
	as, err := ecdh.P256().NewPublicKey(asPub)
	if err != nil {
		return nil, err
	}
	secret, err := ua.ECDH(as)
	if err != nil {
		return nil, err
	}
	cek, nonce, err := pushKeys(secret, auth, salt, ua.PublicKey().Bytes(), asPub)
	if err != nil {
		return nil, err
	}
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, err
	}
	pt = bytes.TrimRight(pt, "\x00")
	if len(pt) == 0 || pt[len(pt)-1] != 2 {
		return nil, errors.New("no last-record delimiter")
	}
	return pt[:len(pt)-1], nil
}

func unb64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 8291, appendix A: the same keys and salt give the same message.
func TestPushEncryptionRFC8291(t *testing.T) {
	as, err := ecdh.P256().NewPrivateKey(unb64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	ua, err := ecdh.P256().NewPrivateKey(unb64(t, "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"))
	if err != nil {
		t.Fatal(err)
	}
	if b64.EncodeToString(ua.PublicKey().Bytes()) != "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4" {
		t.Fatal("the RFC's user agent key")
	}
	auth, salt := unb64(t, "BTBZMqHH6r4Tts7J_aSIgg"), unb64(t, "DGv6ra1nlYgDCS1FRnbzlw")
	got, err := encryptPush([]byte("When I grow up, I want to be a watermelon"), ua.PublicKey().Bytes(), auth, as, salt)
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if b64.EncodeToString(got) != want {
		t.Fatalf("message:\n%s\nwant\n%s", b64.EncodeToString(got), want)
	}
	if pt, err := decryptPush(got, ua, auth); err != nil || string(pt) != "When I grow up, I want to be a watermelon" {
		t.Fatalf("decrypted %q, %v", pt, err)
	}
}

func TestPushEncryptionRoundTrip(t *testing.T) {
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	rand.Read(auth)
	msg := []byte(`{"title":"Наина ждёт твоего ответа"}`)
	a, _ := encryptPush(msg, ua.PublicKey().Bytes(), auth, nil, nil)
	b, _ := encryptPush(msg, ua.PublicKey().Bytes(), auth, nil, nil)
	if bytes.Equal(a, b) {
		t.Fatal("two pushes sealed alike: the key and salt are not fresh")
	}
	if pt, err := decryptPush(a, ua, auth); err != nil || !bytes.Equal(pt, msg) {
		t.Fatalf("decrypted %q, %v", pt, err)
	}
	if _, err := decryptPush(a, ua, make([]byte, 16)); err == nil {
		t.Fatal("opened with another auth secret")
	}
}

// checkJWT verifies a VAPID JWT against the key given beside it and returns its claims.
func checkJWT(t *testing.T, jwt string, pubKey []byte) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt %q", jwt)
	}
	if h := string(unb64(t, parts[0])); h != `{"typ":"JWT","alg":"ES256"}` {
		t.Fatalf("header %s", h)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pubKey)
	if err != nil {
		t.Fatal(err)
	}
	sig := unb64(t, parts[2])
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("the JWT does not verify with the public key")
	}
	var claims map[string]any
	json.Unmarshal(unb64(t, parts[1]), &claims)
	return claims
}

func TestVAPIDJWT(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	exp := time.Now().Add(12 * time.Hour)
	jwt, err := vapidJWT(key, "https://fcm.googleapis.com", "https://mac.tail1.ts.net", exp)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := key.PublicKey.Bytes()
	c := checkJWT(t, jwt, pub)
	if c["aud"] != "https://fcm.googleapis.com" || c["sub"] != "https://mac.tail1.ts.net" || c["exp"] != float64(exp.Unix()) {
		t.Fatalf("claims %v", c)
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	otherPub, _ := other.PublicKey.Bytes()
	parts := strings.Split(jwt, ".")
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig := unb64(t, parts[2])
	op, _ := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), otherPub)
	if ecdsa.Verify(op, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("verified with another key")
	}
}

// fakePush is a push service: it takes each request, checks its form and
// opens its payload with the device's keys.
type fakePush struct {
	t      *testing.T
	srv    *httptest.Server
	ua     *ecdh.PrivateKey
	auth   []byte
	status atomic.Int64
	got    chan notice
}

func newFakePush(t *testing.T) *fakePush {
	f := &fakePush{t: t, got: make(chan notice, 16)}
	f.status.Store(http.StatusCreated)
	f.ua, _ = ecdh.P256().GenerateKey(rand.Reader)
	f.auth = make([]byte, 16)
	rand.Read(f.auth)
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "vapid t=")
		jwt, k, ok2 := strings.Cut(auth, ", k=")
		if !ok || !ok2 || r.Method != http.MethodPost || r.Header.Get("Content-Encoding") != "aes128gcm" || r.Header.Get("TTL") == "" {
			t.Errorf("malformed push: %s %v", r.Method, r.Header)
		}
		c := checkJWT(t, jwt, unb64(t, k))
		if sub := fmt.Sprint(c["sub"]); c["aud"] != "https://"+r.Host || !strings.HasPrefix(sub, "https://") && !strings.HasPrefix(sub, "mailto:") {
			t.Errorf("claims %v, want aud https://%s", c, r.Host)
		}
		body, _ := io.ReadAll(r.Body)
		pt, err := decryptPush(body, f.ua, f.auth)
		if err != nil {
			t.Errorf("payload: %v", err)
		}
		var n notice
		json.Unmarshal(pt, &n)
		w.WriteHeader(int(f.status.Load()))
		f.got <- n
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePush) sub() pushSub {
	s := pushSub{Endpoint: f.srv.URL + "/push/1", Lang: "ru", Origin: "https://mac.tail1.ts.net"}
	s.Keys.P256dh, s.Keys.Auth = b64.EncodeToString(f.ua.PublicKey().Bytes()), b64.EncodeToString(f.auth)
	return s
}

func (f *fakePush) next() (notice, bool) {
	select {
	case n := <-f.got:
		return n, true
	case <-time.After(20 * time.Second):
		return notice{}, false
	}
}

func (f *fakePush) none() bool {
	select {
	case n := <-f.got:
		f.t.Errorf("unexpected push %+v", n)
		return false
	case <-time.After(200 * time.Millisecond):
		return true
	}
}

func still() bool { return true }

func testPusher(t *testing.T) (*pusher, *fakePush) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	p, f := newPusher(dir, s), newFakePush(t)
	t.Cleanup(p.mu.Lock) // what is still on its way writes no more in a folder being removed
	p.hc = f.srv.Client()
	if _, err := p.publicKey(); err != nil {
		t.Fatal(err)
	}
	if err := p.add(f.sub(), ""); err != nil {
		t.Fatal(err)
	}
	return p, f
}

func TestPushOncePerItemAndNotWhileLooking(t *testing.T) {
	p, f := testPusher(t)
	p.notify("ask:1", "ask", "naina", "SETTINGS-311", still)
	n, ok := f.next()
	if !ok || n.Title != "naina ждёт твоего ответа" || n.Body != "SETTINGS-311" || n.URL != "/SETTINGS-311?at=1" || n.Tag != "ask:1" {
		t.Fatalf("push %+v, %v", n, ok)
	}
	p.notify("ask:1", "ask", "naina", "SETTINGS-311", still)
	f.none()
	p.look()
	p.notify("perm:naina:1", "perm", "naina", "", still)
	f.none()
	p.looked.Store(time.Now().Add(-2 * presence).UnixMilli())
	p.notify("perm:naina:1", "perm", "naina", "", still)
	f.none()                                                  // seen while the human looked: it is not news later
	p.looked.Store(time.Now().Add(3 * time.Hour).UnixMilli()) // the clock was set back three hours since the look
	p.notify("perm:naina:back", "perm", "naina", "", still)
	if _, ok := f.next(); !ok {
		t.Fatal("a clock set back silences the phone")
	}
	// The key and the subscription outlive the daemon.
	q := newPusher(p.dir, p.store)
	if a, _ := p.publicKey(); len(q.subs) != 1 || q.key == nil || func() string { b, _ := q.publicKey(); return b }() != a {
		t.Fatal("push.json lost the key or the subscription")
	}
	f.status.Store(http.StatusGone)
	p.notify("perm:naina:2", "perm", "naina", "", still)
	f.next()
	storetest.Eventually(t, "a subscription its service forgot (410) dropped", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.subs) == 0
	})
}

// A page closed, or another window put over it, just before the question came: by its last asking it is in sight for a
// minute more, and nobody looks. One that is there asks again in seconds, and the question is seen on it.
func TestPushWhenThePageWasLeftJustBefore(t *testing.T) {
	p, f := testPusher(t)
	p.glance = 100 * time.Millisecond
	p.look()
	p.notify("ask:1", "ask", "naina", "r1", still)
	if n, ok := f.next(); !ok || n.Tag != "ask:1" {
		t.Fatalf("the page was left, and the phone is silent: %+v %v", n, ok)
	}
	p.notify("ask:2", "ask", "naina", "r1", still)
	p.look() // it is there
	f.none()
	p.notify("ask:3", "ask", "naina", "r1", func() bool { return false }) // answered meanwhile
	f.none()
}

// A notice the network or the service did not take goes again; one it refused does not, nor one the human has looked since.
func TestPushGoesAgainAfterAFailure(t *testing.T) {
	p, f := testPusher(t)
	p.again = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond}
	f.status.Store(http.StatusServiceUnavailable)
	p.notify("ask:1", "ask", "naina", "r1", still)
	f.next()
	f.status.Store(http.StatusCreated)
	if n, ok := f.next(); !ok || n.Tag != "ask:1" {
		t.Fatalf("after a 503: %+v %v", n, ok)
	}
	f.none()
	if b := p.failed(); len(b) > 0 {
		t.Errorf("one that came in the end is called failed: %v", b)
	}
	f.status.Store(http.StatusBadRequest)
	p.notify("ask:2", "ask", "naina", "r1", still)
	f.next()
	f.none()
	if b := p.failed()[f.sub().Endpoint]; !strings.Contains(b.Why, "400 Bad Request") { // for the page to say it at the switch
		t.Errorf("one refused: %+v", b)
	}
	f.status.Store(http.StatusServiceUnavailable)
	p.notify("ask:3", "ask", "naina", "r1", still)
	f.next()
	p.look()
	f.none()
	// What was answered on another device meanwhile, or a device that turned them off, gets no second one.
	p.looked.Store(0)
	p.notify("ask:4", "ask", "naina", "r1", func() bool { return false })
	f.next()
	f.none()
	p.notify("ask:5", "ask", "naina", "r1", still)
	f.next()
	p.drop(f.sub().Endpoint)
	f.none()
}

// The daemon restarts with every build. A question its last one had not got through with, or was not told of, is the
// next one's; what went, or was seen on the page, does not ring again.
func TestPushLeftByAStoppedDaemonGoesFromTheNext(t *testing.T) {
	p, f := testPusher(t)
	s := p.store
	s.Join("bot")
	ask := func(text string) string {
		return storetest.MustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: text, To: []string{"alice"}}).ID
	}
	run := func(p *pusher) context.CancelFunc {
		ctx, stop := context.WithCancel(context.Background())
		go p.watch(ctx)
		return stop
	}
	p.glance = time.Hour
	stop := run(p)
	went := ask("one?")
	if n, ok := f.next(); !ok || n.Tag != "ask:"+went {
		t.Fatalf("%+v %v", n, ok)
	}
	storetest.Eventually(t, "it is written down", func() bool {
		b, _ := os.ReadFile(p.path)
		return bytes.Contains(b, []byte(went))
	})
	p.look() // the page is there, or was a moment ago: the question waits to see, and the daemon stops
	held := ask("two?")
	storetest.Eventually(t, "it is in hand", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.hand["ask:"+held]
	})
	stop()
	time.Sleep(20 * time.Millisecond)
	late := ask("three?") // while it stops
	answered := ask("four?")
	storetest.MustPost(t, s, "", "r1", "answer", fold.AnswerBody{Ask: answered, Text: "yes"})

	q := newPusher(p.dir, s)
	t.Cleanup(q.mu.Lock)
	q.hc = p.hc
	defer run(q)()
	got := map[string]bool{}
	for range 2 {
		n, _ := f.next()
		got[n.Tag] = true
	}
	if !got["ask:"+held] || !got["ask:"+late] {
		t.Errorf("rang for %v, want two and three", got)
	}
	f.none()
}

// push.json of a Crew that did not keep what went: its open questions do not all ring at the update.
func TestPushSaysNothingOfBeforeTheUpdate(t *testing.T) {
	p, f := testPusher(t)
	p.store.Join("bot")
	storetest.MustPost(t, p.store, "bot", "r1", "ask", fold.AskBody{Text: "one?", To: []string{"alice"}})
	b, _ := json.Marshal(map[string]any{"key": func() string { raw, _ := p.key.Bytes(); return b64.EncodeToString(raw) }(), "subs": p.subs})
	if err := os.WriteFile(p.path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	q := newPusher(p.dir, p.store)
	t.Cleanup(q.mu.Lock)
	q.hc = p.hc
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go q.watch(ctx)
	f.none()
}

// A question of another device's agent that came hours late, the laptop asleep meanwhile, still waits: the phone is
// told. A message that old, and a question of days ago, are not news.
func TestPushOnAQuestionSyncedLate(t *testing.T) {
	p, f := testPusher(t)
	p.store.Join("bot")
	ask := storetest.MustPost(t, p.store, "bot", "r1", "ask", fold.AskBody{Text: "one?", To: []string{"alice"}})
	msg := storetest.MustPost(t, p.store, "bot", "r1", "msg", fold.MsgBody{Text: "@alice look"})
	hours := (3 * time.Hour).Milliseconds()
	ask.TS, msg.TS = ask.TS-hours, msg.TS-hours
	p.entry(msg)
	f.none()
	p.entry(ask)
	if n, ok := f.next(); !ok || n.Tag != "ask:"+ask.ID {
		t.Errorf("three hours late: %+v %v", n, ok)
	}
	old := storetest.MustPost(t, p.store, "bot", "r1", "ask", fold.AskBody{Text: "two?", To: []string{"alice"}})
	old.TS -= 25 * time.Hour.Milliseconds()
	p.entry(old)
	f.none()
}

// A line down for ten minutes, or a service that refuses for as long, does not cost the human the question: it goes
// again for an hour, and meanwhile the page says why the phone is silent.
func TestPushGoesOnTryingForAnHour(t *testing.T) {
	p, f := testPusher(t)
	var all time.Duration
	for i, w := range p.again {
		if all += w; i > 0 && w > 5*time.Minute || w < p.again[max(0, i-1)] {
			t.Errorf("wait %d is %v", i, w)
		}
	}
	if all < 55*time.Minute || all > 65*time.Minute {
		t.Errorf("tried for %v", all)
	}
	p.again = slices.Repeat([]time.Duration{20 * time.Millisecond}, len(p.again))
	f.status.Store(http.StatusTooManyRequests)
	p.notify("ask:1", "ask", "naina", "r1", still)
	for range 5 {
		if _, ok := f.next(); !ok {
			t.Fatal("given up")
		}
	}
	if b := p.failed()[f.sub().Endpoint]; !strings.Contains(b.Why, "429") {
		t.Errorf("still trying, and the page says nothing: %+v", b)
	}
	f.status.Store(http.StatusCreated)
	storetest.Eventually(t, "it got there", func() bool { return len(p.failed()) == 0 })
}

// A laptop that slept or switched its VPN holds a dead connection to the push service: nothing comes back on it, and
// nothing says so. The next push does not go there.
func TestPushAfterItsConnectionDied(t *testing.T) {
	p, f := testPusher(t)
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(f.srv.Config.Handler)
	srv.EnableHTTP2 = true // as the services answer
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	p.hc = newPusher(t.TempDir(), p.store).hc // the daemon's own, trusting the test's certificate
	p.hc.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	s := f.sub()
	s.Endpoint = srv.URL + "/push/1"
	for range 2 {
		if err := p.send(s, notice{Title: "hi"}); err != nil {
			t.Fatal(err)
		}
	}
	if n := conns.Load(); n != 2 {
		t.Fatalf("two pushes over %d connections", n)
	}
}

func TestPushOnAsksAndMentions(t *testing.T) {
	p, f := testPusher(t)
	s := p.store
	s.Join("bot")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.watch(ctx)
	time.Sleep(50 * time.Millisecond) // subscribed
	storetest.MustPost(t, s, "", "r1", "ask", fold.AskBody{Text: "anyone?", To: []string{"all"}})
	f.none() // the human's own
	storetest.MustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "ok", To: []string{"all"}})
	f.none() // a message to all names nobody
	ask := storetest.MustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "rebuild?", To: []string{"alice"}})
	if n, ok := f.next(); !ok || n.Title != "bot ждёт твоего ответа" || n.URL != "/r1?at="+ask.ID || n.Tag != "ask:"+ask.ID || strings.Contains(n.Title+n.Body, "rebuild") {
		t.Fatalf("ask push %+v, %v", n, ok)
	}
	storetest.MustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "@alice done"})
	if n, ok := f.next(); !ok || n.Title != "bot пишет тебе" || strings.Contains(n.Body, "done") {
		t.Fatalf("mention push %+v, %v", n, ok)
	}
	storetest.MustPost(t, s, "", "r1", "mute", fold.MuteBody{On: true}) // the bell off: not to be woken from here
	storetest.MustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "@alice more"})
	storetest.MustPost(t, s, "bot", "r1", "ask", fold.AskBody{Text: "and now?", To: []string{"alice"}})
	f.none()
	storetest.MustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "back"}) // a word of the human's there turns it on
	storetest.MustPost(t, s, "bot", "r1", "msg", fold.MsgBody{Text: "@alice hi"})
	if n, ok := f.next(); !ok || n.Title != "bot пишет тебе" {
		t.Fatalf("unmuted: %+v, %v", n, ok)
	}
	storetest.MustPost(t, s, "", "ae6d99562ec3", "card", fold.CardBody{Fields: map[string]string{"topic": "Landing"}}) // opened by its title
	storetest.MustPost(t, s, "bot", "ae6d99562ec3", "msg", fold.MsgBody{Text: "@alice look"})
	if n, ok := f.next(); !ok || n.Body != "Landing" || !strings.HasPrefix(n.URL, "/ae6d99562ec3?at=") {
		t.Fatalf("a room opened by its title: %+v, %v", n, ok)
	}
	guest := storetest.Open(t, t.TempDir()) // another person, let into the room by an invite
	bobbot, err := guest.Join("bobbot")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Admit("r1", "bob", guest.OwnerKey(), "bobbot", bobbot); err != nil {
		t.Fatal(err)
	}
	if err := guest.Host("r1", s.OwnerKey(), "bobbot"); err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, guest, "", "r1", "msg", fold.MsgBody{Text: "have a look", To: []string{"alice"}})
	if _, err := s.Ingest(storetest.Lines(guest), guest.OwnerKey()); err != nil {
		t.Fatal(err)
	}
	if n, ok := f.next(); !ok || n.Title != "bob пишет тебе" || !strings.HasPrefix(n.URL, "/r1?at=") {
		t.Fatalf("a colleague's mention: %+v, %v", n, ok)
	}
	p.asking("bot", 42, still)
	if n, ok := f.next(); !ok || n.Title != "bot ждёт разрешения" || n.URL != "/" {
		t.Fatalf("permission push %+v, %v", n, ok)
	}
}

func TestUIGuardHTTPSHost(t *testing.T) {
	t.Setenv("CREW_UI_HOSTS", "mac.tail1.ts.net, other.tail1.ts.net")
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }), "TOK", "127.0.0.1:7878", loadAuth(t.TempDir()))
	do := func(method, host, path, origin string, cookie bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7878"+path, strings.NewReader("{}"))
		r.Host, r.RemoteAddr = host, "127.0.0.1:50000" // tailscale serve proxies from this machine
		r.Header.Set("X-Forwarded-Proto", "https")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if cookie {
			r.AddCookie(&http.Cookie{Name: "crew-7878", Value: "TOK"})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := do("GET", "mac.tail1.ts.net", "/?t=TOK", "", false)
	if c := w.Result().Cookies(); w.Code != http.StatusSeeOther || len(c) != 1 || !c[0].Secure || c[0].MaxAge <= 0 || c[0].Value != "TOK" {
		t.Fatalf("login over https: %d %v", w.Code, w.Result().Cookies())
	}
	if w := do("POST", "mac.tail1.ts.net", "/api/post", "https://mac.tail1.ts.net", true); w.Code != http.StatusOK {
		t.Fatalf("a write from the https page: %d %s", w.Code, w.Body)
	}
	for _, c := range [][2]string{{"evil.tail1.ts.net", "https://evil.tail1.ts.net"}, {"mac.tail1.ts.net.evil.com", ""}, {"mac.tail1.ts.net", "https://other.tail1.ts.net"}, {"mac.tail1.ts.net", "http://evil.example"}} {
		if w := do("POST", c[0], "/api/post", c[1], true); w.Code != http.StatusForbidden {
			t.Errorf("host %s origin %s: %d", c[0], c[1], w.Code)
		}
	}
	if w := do("GET", "evil.tail1.ts.net", "/?t=TOK", "", false); w.Code != http.StatusForbidden {
		t.Errorf("login at a host not allowed: %d", w.Code)
	}
	// The app's files: public, the manifest starting at the login link only for a signed-in page.
	for cookie, want := range map[bool]string{false: `"start_url":"/"`, true: `"start_url":"/?t=TOK"`} {
		if w := do("GET", "mac.tail1.ts.net", "/manifest.webmanifest", "", cookie); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Errorf("manifest, cookie %v: %d %s", cookie, w.Code, w.Body)
		}
	}
	if w := do("GET", "mac.tail1.ts.net", "/sw.js", "", false); w.Code != http.StatusOK {
		t.Errorf("the worker without the cookie: %d", w.Code)
	}
	if w := do("GET", "mac.tail1.ts.net", "/api/rooms", "", false); w.Code != http.StatusUnauthorized {
		t.Errorf("the API without the cookie: %d", w.Code)
	}
}

func TestPushSubscribeFromThePageOnly(t *testing.T) {
	d, c := startTest(t)
	if !d.push.inSight() {
		t.Error("a page open through the restart is not thought of: the phone rings under its human's eyes")
	}
	f := newFakePush(t)
	d.push.mu.Lock()
	d.push.hc = f.srv.Client()
	d.push.mu.Unlock()
	if err := c.Post("/api/push", f.sub(), nil); err == nil || !strings.Contains(err.Error(), "on the page") {
		t.Fatalf("a local tool subscribed: %v", err)
	}
	token, _ := uiToken(d.Dir)
	cookie := &http.Cookie{Name: "crew-" + d.uiAddr[strings.LastIndex(d.uiAddr, ":")+1:], Value: token}
	req, _ := http.NewRequest("GET", "http://"+d.uiAddr+"/api/push", nil)
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var k struct{ Key string }
	json.NewDecoder(resp.Body).Decode(&k)
	resp.Body.Close()
	if len(unb64(t, k.Key)) != 65 {
		t.Fatalf("key %q", k.Key)
	}
	b, _ := json.Marshal(f.sub())
	req, _ = http.NewRequest("POST", "http://"+d.uiAddr+"/api/push", bytes.NewReader(b))
	req.AddCookie(cookie)
	req.Header.Set("Origin", "https://mac.tail1.ts.net") // not this host: refused as any other origin
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("subscribe from another origin: %d", resp.StatusCode)
	}
	req, _ = http.NewRequest("POST", "http://"+d.uiAddr+"/api/push", bytes.NewReader(b))
	req.AddCookie(cookie)
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusOK {
		t.Fatalf("subscribe: %d", resp.StatusCode)
	}
	if n, ok := f.next(); !ok || n.Title != "Уведомления Crew включены" {
		t.Fatalf("the first push: %+v %v", n, ok)
	}
	// The browser renews it: the worker posts the new one with the old
	// endpoint, then the page as it opens posts what it has. No notice.
	old := f.sub()
	renewed := old
	renewed.Endpoint, renewed.Lang = f.srv.URL+"/push/2", ""
	for _, q := range []map[string]any{{"endpoint": renewed.Endpoint, "keys": renewed.Keys, "old": old.Endpoint}, {"endpoint": renewed.Endpoint, "keys": renewed.Keys, "lang": "ru", "old": renewed.Endpoint}} {
		b, _ := json.Marshal(q)
		req, _ = http.NewRequest("POST", "http://"+d.uiAddr+"/api/push", bytes.NewReader(b))
		req.AddCookie(cookie)
		if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusOK {
			t.Fatalf("renew %v: %d", q, resp.StatusCode)
		}
		f.none()
		d.push.mu.Lock()
		subs := slices.Clone(d.push.subs)
		d.push.mu.Unlock()
		if len(subs) != 1 || subs[0].Endpoint != renewed.Endpoint || subs[0].Lang != "ru" {
			t.Fatalf("after renew %v: %+v", q, subs)
		}
	}
}

// A tab out of sight asks who waits too, for its title: that is nobody looking, and the phone rings.
func TestATabOutOfSightIsNoLook(t *testing.T) {
	d, _ := startTest(t)
	token, _ := uiToken(d.Dir)
	looks := func(path string) int64 {
		was := d.push.looks.Load()
		req, _ := http.NewRequest("GET", "http://"+d.uiAddr+path, nil)
		req.AddCookie(&http.Cookie{Name: "crew-" + d.uiAddr[strings.LastIndex(d.uiAddr, ":")+1:], Value: token})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return d.push.looks.Load() - was
	}
	if n := looks("/api/busy?seen=-1"); n != 1 {
		t.Errorf("a page in sight: %d looks", n)
	}
	if n := looks("/api/busy?seen=-1&away=1"); n != 0 {
		t.Errorf("a tab out of sight: %d looks", n)
	}
}

// One device's notifications turned off, or its session ended, leave the others' on.
func TestPushOffIsOneDevices(t *testing.T) {
	p, f := testPusher(t)
	phone, tablet := f.sub(), f.sub()
	phone.Endpoint, phone.Session = f.srv.URL+"/push/phone", "s1"
	tablet.Endpoint, tablet.Session = f.srv.URL+"/push/tablet", "s2"
	for _, s := range []pushSub{phone, tablet} {
		if err := p.add(s, ""); err != nil {
			t.Fatal(err)
		}
	}
	on := func() (got [3]bool) {
		q := newPusher(p.dir, p.store) // as the next daemon reads them
		for i, s := range []pushSub{f.sub(), phone, tablet} {
			got[i] = p.has(s)
			if q.has(s) != got[i] {
				t.Errorf("%s: %v here, not on the disk", s.Endpoint, got[i])
			}
		}
		return got
	}
	if got := on(); got != [3]bool{true, true, true} {
		t.Fatalf("on: %v", got)
	}
	if p.sessionEnded("s1"); on() != [3]bool{true, false, true} {
		t.Errorf("the phone signed out: %v", on())
	}
	if err := p.drop(tablet.Endpoint); err != nil || on() != [3]bool{true, false, false} {
		t.Errorf("the tablet's turned off: %v %v", on(), err)
	}
}
