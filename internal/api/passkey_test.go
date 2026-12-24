package api

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// kv: a CBOR map, its keys and values in turn and in this order.
type kv []any

// enc is a tiny CBOR encoder, for what an authenticator sends.
func enc(v any) []byte {
	head := func(major byte, n uint64) []byte {
		switch {
		case n < 24:
			return []byte{major<<5 | byte(n)}
		case n < 1<<8:
			return []byte{major<<5 | 24, byte(n)}
		case n < 1<<16:
			return binary.BigEndian.AppendUint16([]byte{major<<5 | 25}, uint16(n))
		}
		return binary.BigEndian.AppendUint32([]byte{major<<5 | 26}, uint32(n))
	}
	var out []byte
	switch v := v.(type) {
	case int:
		if v < 0 {
			return head(1, uint64(-1-v))
		}
		return head(0, uint64(v))
	case []byte:
		return append(head(2, uint64(len(v))), v...)
	case string:
		return append(head(3, uint64(len(v))), v...)
	case bool:
		return head(7, map[bool]uint64{false: 20, true: 21}[v])
	case []any:
		out = head(4, uint64(len(v)))
		for _, x := range v {
			out = append(out, enc(x)...)
		}
	case kv:
		out = head(5, uint64(len(v)/2))
		for _, x := range v {
			out = append(out, enc(x)...)
		}
	}
	return out
}

func TestCBOR(t *testing.T) {
	b := append(enc(kv{1, 2, 3, -7, -1, []byte{9, 8}, "fmt", "none", "list", []any{true, false, 300, 70000, -500}}), 0xAA)
	v, rest, err := cbor(b, 0)
	m, _ := v.(map[any]any)
	if err != nil || len(rest) != 1 || rest[0] != 0xAA || m[int64(1)] != int64(2) || m[int64(3)] != int64(-7) || string(m[int64(-1)].([]byte)) != "\x09\x08" || m["fmt"] != "none" {
		t.Fatalf("%v %v %x", v, err, rest)
	}
	if l := m["list"].([]any); len(l) != 5 || l[0] != true || l[2] != int64(300) || l[3] != int64(70000) || l[4] != int64(-500) {
		t.Fatalf("the list: %v", l)
	}
	deep := enc(1)
	for range 20 {
		deep = append([]byte{0x81}, deep...)
	}
	for name, b := range map[string][]byte{
		"empty": nil, "cut text": {0x63, 'a'}, "cut length": {0x19, 1}, "indefinite": {0x5f, 0x41, 1, 0xff}, "huge bytes": {0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"huge array": {0x9b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, "a float": {0xf9, 0, 0}, "a tag": {0xc1, 0}, "a byte key": {0xa1, 0x41, 1, 1}, "deep": deep,
		"over int64": {0x1b, 0x80, 0, 0, 0, 0, 0, 0, 0},
	} {
		if _, _, err := cbor(b, 0); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// authenticator is a passkey made in the test: its key, its id, its counter.
type authenticator struct {
	id, cose []byte
	sign     func(msg []byte) []byte
	count    uint32
}

func newAuthenticator(t *testing.T, alg int) *authenticator {
	a := &authenticator{id: randBytes(16)}
	switch alg {
	case -7:
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		p, _ := k.PublicKey.Bytes()
		a.cose = enc(kv{1, 2, 3, -7, -1, 1, -2, p[1:33], -3, p[33:]})
		a.sign = func(msg []byte) []byte {
			h := sha256.Sum256(msg)
			s, _ := ecdsa.SignASN1(rand.Reader, k, h[:])
			return s
		}
	case -8:
		pub, k, _ := ed25519.GenerateKey(rand.Reader)
		a.cose = enc(kv{1, 1, 3, -8, -1, 6, -2, []byte(pub)})
		a.sign = func(msg []byte) []byte { return ed25519.Sign(k, msg) }
	case -257:
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		a.cose = enc(kv{1, 3, 3, -257, -1, k.N.Bytes(), -2, big.NewInt(int64(k.E)).Bytes()})
		a.sign = func(msg []byte) []byte {
			h := sha256.Sum256(msg)
			s, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, h[:])
			return s
		}
	}
	return a
}

func (a *authenticator) data(rpID string, flags byte) []byte {
	h := sha256.Sum256([]byte(rpID))
	b := binary.BigEndian.AppendUint32(append(h[:], flags), a.count)
	if flags&flagAT != 0 {
		b = append(binary.BigEndian.AppendUint16(append(b, make([]byte, 16)...), uint16(len(a.id))), a.id...)
		b = append(b, a.cose...)
	}
	return b
}

func clientJSON(kind, challenge, origin string) []byte {
	b, _ := json.Marshal(map[string]any{"type": "webauthn." + kind, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return b
}

// create registers a, as navigator.credentials.create would.
func (a *authenticator) create(u uiTest, s *http.Cookie, rpID, origin string, flags byte) *http.Response {
	var o struct {
		Challenge string
		RP        struct{ ID string }
	}
	json.NewDecoder(u.do("POST", "/api/passkey/begin", map[string]string{"password": "correct horse"}, s).Body).Decode(&o)
	if o.RP.ID != "localhost" {
		u.t.Fatalf("the RP ID: %+v", o)
	}
	att := enc(kv{"fmt", "none", "attStmt", kv{}, "authData", a.data(rpID, flags)})
	return u.do("POST", "/api/passkey", map[string]any{"id": b64.EncodeToString(a.id), "name": "test key", "response": map[string]string{
		"clientDataJSON": b64.EncodeToString(clientJSON("create", o.Challenge, origin)), "attestationObject": b64.EncodeToString(att)}}, s)
}

// get logs in by a, as navigator.credentials.get would; spoil spoils what it signs.
func (a *authenticator) get(u uiTest, handle, rpID, origin string, flags byte, spoil func(cd, ad, sig []byte) ([]byte, []byte, []byte)) *http.Response {
	var o struct{ Challenge, RPID string }
	json.NewDecoder(u.do("POST", "/api/login/passkey/begin", struct{}{}, nil).Body).Decode(&o)
	if o.RPID != "localhost" || o.Challenge == "" {
		u.t.Fatalf("the login's options: %+v", o)
	}
	a.count++
	cd, ad := clientJSON("get", o.Challenge, origin), a.data(rpID, flags)
	h := sha256.Sum256(cd)
	sig := a.sign(append(slices.Clone(ad), h[:]...))
	if spoil != nil {
		cd, ad, sig = spoil(cd, ad, sig)
	}
	return u.do("POST", "/api/login/passkey", map[string]any{"id": b64.EncodeToString(a.id), "response": map[string]string{
		"clientDataJSON": b64.EncodeToString(cd), "authenticatorData": b64.EncodeToString(ad), "signature": b64.EncodeToString(sig), "userHandle": handle}}, nil)
}

func TestPasskeys(t *testing.T) {
	d, c := startTest(t)
	_, port, _ := net.SplitHostPort(d.uiAddr)
	u, origin := uiTest{t, "http://localhost:" + port}, "http://localhost:"+port
	if r := u.do("POST", "/api/login/passkey/begin", struct{}{}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("a login's options on localhost: %d", r.StatusCode)
	}
	if r := uiClient(t, d).do("POST", "/api/login/passkey/begin", struct{}{}, nil); r.StatusCode != http.StatusBadRequest || !strings.Contains(read(r), "only the password") {
		t.Fatalf("at an address over http: %d", r.StatusCode)
	}
	if err := c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil); err != nil {
		t.Fatal(err)
	}
	s := u.login("alice", "correct horse")
	const reg, login = flagUP | flagUV | flagAT, flagUP | flagUV
	keys := map[int]*authenticator{-7: newAuthenticator(t, -7), -8: newAuthenticator(t, -8), -257: newAuthenticator(t, -257)}
	for alg, a := range keys {
		if r := a.create(u, s, "localhost", origin, reg); r.StatusCode != http.StatusOK {
			t.Fatalf("register %d: %d %s", alg, r.StatusCode, read(r))
		}
	}
	es := keys[-7]
	if r := es.create(u, s, "localhost", origin, reg); r.StatusCode != http.StatusConflict {
		t.Fatalf("the same passkey twice: %d", r.StatusCode)
	}
	if r := newAuthenticator(t, -8).create(u, s, "localhost", "http://evil.example", reg); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("a registration from another origin: %d", r.StatusCode)
	}
	var acct struct {
		Passkeys []passkeyView
	}
	json.NewDecoder(u.do("GET", "/api/account", nil, s).Body).Decode(&acct)
	if len(acct.Passkeys) != 3 || acct.Passkeys[0].Name != "test key" {
		t.Fatalf("the passkeys: %+v", acct.Passkeys)
	}
	d.auth.mu.Lock()
	handle := d.auth.acct.Handle
	d.auth.mu.Unlock()
	for alg, a := range keys {
		r := a.get(u, handle, "localhost", origin, login, nil)
		if r.StatusCode != http.StatusOK || len(r.Cookies()) != 1 || r.Cookies()[0].Name != d.auth.cookie {
			t.Fatalf("log in by %d: %d %s", alg, r.StatusCode, read(r))
		}
		if r := u.do("GET", "/api/rooms", nil, r.Cookies()[0]); r.StatusCode != http.StatusOK {
			t.Fatalf("signed in by passkey %d: %d", alg, r.StatusCode)
		}
	}
	// Each spoils one thing the server checks; none gives a session.
	for name, try := range map[string]func() *http.Response{
		"no challenge of ours": func() *http.Response {
			return es.get(u, handle, "localhost", origin, login, func(cd, ad, sig []byte) ([]byte, []byte, []byte) {
				return clientJSON("get", b64.EncodeToString(randBytes(32)), origin), ad, sig
			})
		},
		"another origin":       func() *http.Response { return es.get(u, handle, "localhost", "http://evil.example", login, nil) },
		"another site's RP ID": func() *http.Response { return es.get(u, handle, "evil.example", origin, login, nil) },
		"a spoilt signature": func() *http.Response {
			return es.get(u, handle, "localhost", origin, login, func(cd, ad, sig []byte) ([]byte, []byte, []byte) { sig[len(sig)-1] ^= 1; return cd, ad, sig })
		},
		"no user present":  func() *http.Response { return es.get(u, handle, "localhost", origin, flagUV, nil) },
		"no user verified": func() *http.Response { return es.get(u, handle, "localhost", origin, flagUP, nil) },
		"another handle": func() *http.Response {
			return es.get(u, b64.EncodeToString(randBytes(16)), "localhost", origin, login, nil)
		},
		"a counter gone back": func() *http.Response {
			es.count = 0 // it signs 1, the count the first login left
			return es.get(u, handle, "localhost", origin, login, nil)
		},
	} {
		d.auth.mu.Lock()
		clear(d.auth.fails) // a sixth failure would wait
		d.auth.mu.Unlock()
		if r := try(); r.StatusCode != http.StatusUnauthorized || len(r.Cookies()) != 0 {
			t.Errorf("%s: %d", name, r.StatusCode)
		}
	}
	for alg, a := range keys { // each by its own algorithm
		d.auth.mu.Lock()
		clear(d.auth.fails)
		d.auth.mu.Unlock()
		a.count += 10
		if r := a.get(u, handle, "localhost", origin, login, func(cd, ad, sig []byte) ([]byte, []byte, []byte) { sig[len(sig)-1] ^= 1; return cd, ad, sig }); r.StatusCode != http.StatusUnauthorized || len(r.Cookies()) != 0 {
			t.Errorf("a spoilt signature of %d: %d", alg, r.StatusCode)
		}
	}
	es.count += 10
	if r := es.get(u, "", "localhost", origin, login, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("a counter moved on, no user handle: %d %s", r.StatusCode, read(r))
	}
	// A challenge is good once; a registration's is no login's.
	var o struct{ Challenge string }
	json.NewDecoder(u.do("POST", "/api/passkey/begin", map[string]string{"password": "correct horse"}, s).Body).Decode(&o)
	if d.auth.take("get", o.Challenge) || !d.auth.take("create", o.Challenge) || d.auth.take("create", o.Challenge) {
		t.Error("a challenge taken by the wrong kind, or twice")
	}
	// A session alone registers no passkey: the page gives the password first.
	for _, pw := range []string{"", "wrong"} {
		if r := u.do("POST", "/api/passkey/begin", map[string]string{"password": pw}, s); r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("a registration with the password %q: %d", pw, r.StatusCode)
		}
	}
	// Logins asking without end push their own oldest out: a registration and the newest login still go.
	var last string
	for range 300 {
		last = d.auth.challenge("get")
	}
	if d.auth.mu.Lock(); len(d.auth.challenges) > 64 {
		t.Errorf("%d challenges kept", len(d.auth.challenges))
	}
	d.auth.mu.Unlock()
	if r := u.do("POST", "/api/passkey/begin", map[string]string{"password": "correct horse"}, s); r.StatusCode != http.StatusOK || !d.auth.take("get", last) {
		t.Fatalf("after 300 logins' challenges: %d", r.StatusCode)
	}
	if r := u.do("POST", "/api/passkey/begin", struct{}{}, nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a registration signed out: %d", r.StatusCode)
	}
	if r := u.do("POST", "/api/passkey/remove", map[string]string{"id": b64.EncodeToString(es.id)}, s); r.StatusCode != http.StatusOK {
		t.Fatalf("remove: %d", r.StatusCode)
	}
	if r := es.get(u, handle, "localhost", origin, login, nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a removed passkey: %d", r.StatusCode)
	}
	if r := keys[-8].get(u, handle, "localhost", origin, login, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("a passkey after another was removed: %d", r.StatusCode)
	}
}

// What the browser signed is good for the one challenge it was given, once: most passkeys keep no counter (it is always
// 0), and by one of those a login heard on its way would sign in again and again. So for a registration.
func TestPasskeyAnswersItsChallengeOnce(t *testing.T) {
	d, c := startTest(t)
	_, port, _ := net.SplitHostPort(d.uiAddr)
	u, origin := uiTest{t, "http://localhost:" + port}, "http://localhost:"+port
	if err := c.Post("/api/account", map[string]string{"user": "alice", "password": "correct horse"}, nil); err != nil {
		t.Fatal(err)
	}
	s := u.login("alice", "correct horse")
	a := newAuthenticator(t, -8)
	if r := a.create(u, s, "localhost", origin, flagUP|flagAT); r.StatusCode != http.StatusOK {
		t.Fatalf("register: %d %s", r.StatusCode, read(r))
	}
	say := func(challenge, kind string) *http.Response {
		cd, ad := clientJSON(kind, challenge, origin), a.data("localhost", flagUP)
		h := sha256.Sum256(cd)
		return u.do("POST", "/api/login/passkey", map[string]any{"id": b64.EncodeToString(a.id), "response": map[string]string{
			"clientDataJSON": b64.EncodeToString(cd), "authenticatorData": b64.EncodeToString(ad), "signature": b64.EncodeToString(a.sign(append(ad, h[:]...)))}}, nil)
	}
	ours := d.auth.challenge("get")
	for _, x := range []struct {
		what, challenge, kind string
		code                  int
	}{
		{"none of ours", b64.EncodeToString(randBytes(32)), "get", 401},
		{"none", "", "get", 401},
		{"signed as a registration", d.auth.challenge("get"), "create", 401},
		{"given for a registration", d.auth.challenge("create"), "get", 401},
		{"ours", ours, "get", 200},
		{"ours again", ours, "get", 401},
	} {
		if r := say(x.challenge, x.kind); r.StatusCode != x.code || (len(r.Cookies()) == 1) != (x.code == 200) {
			t.Errorf("a login, its challenge %s: %d", x.what, r.StatusCode)
		}
	}
	d.auth.mu.Lock()
	clear(d.auth.fails)
	d.auth.challenges["get:old"] = time.Now().Add(-challengeTTL - time.Second)
	d.auth.mu.Unlock()
	if r := say("old", "get"); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("a login, its challenge run out: %d", r.StatusCode)
	}
	other := newAuthenticator(t, -8)
	att := b64.EncodeToString(enc(kv{"fmt", "none", "attStmt", kv{}, "authData", other.data("localhost", flagUP|flagAT)}))
	for _, x := range []struct {
		what, challenge, kind string
		code                  int
	}{{"none of ours", "x", "create", 400}, {"signed as a login", d.auth.challenge("create"), "get", 400}, {"ours", d.auth.challenge("create"), "create", 200}} {
		if r := u.do("POST", "/api/passkey", map[string]any{"id": "x", "response": map[string]string{"clientDataJSON": b64.EncodeToString(clientJSON(x.kind, x.challenge, origin)), "attestationObject": att}}, s); r.StatusCode != x.code {
			t.Errorf("a registration, its challenge %s: %d %s", x.what, r.StatusCode, read(r))
		}
	}
}
