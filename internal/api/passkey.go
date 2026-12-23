package api

// Passkeys (WebAuthn) without a library: registered while signed in, they log
// in with a discoverable credential, no username asked. The browser offers
// them in a secure context alone: on localhost, and over https (tailscale
// serve's *.ts.net); at a bare address over http only the password works.
// Attestation is none: the key is trusted as the signed-in owner registered
// it, and every login is checked against it.

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	challengeTTL = 2 * time.Minute
	flagUP       = 0x01 // the user was present
	flagUV       = 0x04 // and verified (a PIN, a fingerprint)
	flagAT       = 0x40 // the credential's id and key follow
)

// the algorithms a passkey may sign with, COSE's numbers: ES256, EdDSA, RS256.
var passkeyAlgs = []int{-7, -8, -257}

func fromB64(s string) ([]byte, error) { return b64.DecodeString(strings.TrimRight(s, "=")) }

// credential: what the browser's PublicKeyCredential gives, in its toJSON
// shape (binary in base64url); Name is the one a registration gives it.
type credential struct {
	ID       string
	Name     string
	Response struct{ ClientDataJSON, AttestationObject, AuthenticatorData, Signature, UserHandle string }
}

type passkeyView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Alg     int    `json:"alg"`
	Created int64  `json:"created"`
}

// relyingParty: whom a request's passkey is for: the RP ID, the page's host
// without the port, and the origin its browser signs. An address over http
// has no secure context, and an address is no RP ID anyway.
func relyingParty(r *http.Request) (id, origin string, err error) {
	host := strings.ToLower(r.Host)
	id = host
	if h, _, err := net.SplitHostPort(host); err == nil {
		id = h
	}
	if net.ParseIP(strings.Trim(id, "[]")) != nil || !secure(r) && id != "localhost" && !strings.HasSuffix(id, ".localhost") {
		return "", "", status{http.StatusBadRequest, errors.New("passkeys need https or localhost: at this address only the password works")}
	}
	scheme := "http://"
	if secure(r) {
		scheme = "https://"
	}
	return id, scheme + host, nil
}

// challenge: a new one for a registration (kind "create") or a login ("get"),
// good once within two minutes. Each kind keeps 64 at most, the oldest giving
// way: a login asks for one signed out, and its asking never stops a
// registration, nor the next login.
func (a *auth) challenge(kind string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, oldest := 0, ""
	for k, at := range a.challenges {
		switch {
		case time.Since(at) > challengeTTL:
			delete(a.challenges, k)
		case strings.HasPrefix(k, kind+":"):
			if n++; oldest == "" || at.Before(a.challenges[oldest]) {
				oldest = k
			}
		}
	}
	if n >= 64 {
		delete(a.challenges, oldest)
	}
	c := b64.EncodeToString(randBytes(32))
	a.challenges[kind+":"+c] = time.Now()
	return c
}

// take spends a challenge: true if it was given for this kind and is still good.
func (a *auth) take(kind, c string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.challenges[kind+":"+c]
	delete(a.challenges, kind+":"+c)
	return ok && time.Since(at) <= challengeTTL
}

// passkeyOptions: what navigator.credentials.create (reg) or .get takes, in
// its JSON shape.
func (a *auth) passkeyOptions(r *http.Request, reg bool) (any, error) {
	id, _, err := relyingParty(r)
	if err != nil {
		return nil, err
	}
	kind := map[bool]string{true: "create", false: "get"}[reg]
	if reg && !a.isSet() {
		return nil, status{http.StatusConflict, errors.New("set a password first: a passkey signs in to the same account")}
	}
	c := a.challenge(kind)
	if !reg {
		return map[string]any{"challenge": c, "rpId": id, "timeout": challengeTTL.Milliseconds(), "userVerification": "preferred"}, nil
	}
	a.mu.Lock()
	if a.acct.Handle == "" { // the user handle: its own per Crew, so two of them on localhost keep both passkeys
		a.acct.Handle = b64.EncodeToString(randBytes(16))
		a.save()
	}
	user, handle := a.acct.User, a.acct.Handle
	exclude := []map[string]string{}
	for _, p := range a.acct.Passkeys {
		exclude = append(exclude, map[string]string{"type": "public-key", "id": p.ID})
	}
	a.mu.Unlock()
	params := []map[string]any{}
	for _, alg := range passkeyAlgs {
		params = append(params, map[string]any{"type": "public-key", "alg": alg})
	}
	return map[string]any{
		"challenge": c, "rp": map[string]string{"id": id, "name": "Crew"},
		"user":             map[string]string{"id": handle, "name": user, "displayName": user},
		"pubKeyCredParams": params, "timeout": challengeTTL.Milliseconds(), "attestation": "none",
		"authenticatorSelection": map[string]any{"residentKey": "required", "requireResidentKey": true, "userVerification": "preferred"},
		"excludeCredentials":     exclude,
	}, nil
}

// clientData checks what the browser signed: the ceremony's type, a challenge
// of ours (spent here), and the page's origin.
func (a *auth) clientData(raw []byte, kind, origin string) error {
	var c struct {
		Type, Challenge, Origin string
		CrossOrigin             bool
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return errors.New("clientDataJSON: " + err.Error())
	}
	switch {
	case !a.take(kind, c.Challenge):
		return errors.New("the challenge is unknown, used or run out: try again")
	case c.Type != "webauthn."+kind:
		return errors.New("clientDataJSON: type " + c.Type)
	case c.Origin != origin || c.CrossOrigin:
		return errors.New("clientDataJSON: origin " + c.Origin)
	}
	return nil
}

type authData struct {
	flags     byte
	count     uint32
	cred, key []byte // with the AT flag: the credential's id and COSE key
}

// parseAuthData reads authenticatorData: the RP ID's hash, the flags, the
// counter and, on a registration, the credential.
func parseAuthData(b []byte, rpID string) (authData, error) {
	short := errors.New("authenticatorData: too short")
	if len(b) < 37 {
		return authData{}, short
	}
	h := sha256.Sum256([]byte(rpID))
	if subtle.ConstantTimeCompare(b[:32], h[:]) != 1 {
		return authData{}, errors.New("the passkey is for another site")
	}
	d := authData{flags: b[32], count: binary.BigEndian.Uint32(b[33:37])}
	if d.flags&flagUP == 0 {
		return authData{}, errors.New("the user was not present")
	}
	if d.flags&flagAT == 0 {
		return d, nil
	}
	b = b[37:]
	if len(b) < 18 { // the AAGUID, then the id's length
		return authData{}, short
	}
	n := int(binary.BigEndian.Uint16(b[16:18]))
	if b = b[18:]; n == 0 || n > 1023 || len(b) < n {
		return authData{}, errors.New("authenticatorData: credential id")
	}
	d.cred, b = b[:n], b[n:]
	_, rest, err := cbor(b, 0) // extensions may follow
	if err != nil {
		return authData{}, err
	}
	d.key = b[:len(b)-len(rest)]
	return d, nil
}

// addPasskey checks a registration and keeps its key.
func (a *auth) addPasskey(r *http.Request, c credential) error {
	id, origin, err := relyingParty(r)
	if err != nil {
		return err
	}
	cd, err := fromB64(c.Response.ClientDataJSON)
	if err != nil {
		return err
	}
	if err := a.clientData(cd, "create", origin); err != nil {
		return err
	}
	ao, err := fromB64(c.Response.AttestationObject)
	if err != nil {
		return err
	}
	v, _, err := cbor(ao, 0)
	att, _ := v.(map[any]any)
	raw, _ := att["authData"].([]byte)
	if err != nil || raw == nil {
		return errors.New("attestationObject: no authData")
	}
	d, err := parseAuthData(raw, id)
	if err != nil {
		return err
	}
	if d.cred == nil {
		return errors.New("authenticatorData: no credential")
	}
	_, alg, err := coseKey(d.key)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(trim(c.Name, 64))
	if name == "" {
		name = "Passkey"
	}
	p := passkey{ID: b64.EncodeToString(d.cred), Key: d.key, Alg: alg, SignCount: d.count, UV: d.flags&flagUV != 0, Name: name, Created: time.Now().UnixMilli()}
	a.mu.Lock()
	defer a.mu.Unlock()
	if slices.ContainsFunc(a.acct.Passkeys, func(k passkey) bool { return k.ID == p.ID }) {
		return status{http.StatusConflict, errors.New("this passkey is registered already")}
	}
	a.acct.Passkeys = append(a.acct.Passkeys, p)
	return a.save()
}

// checkPasskey checks a login's assertion against the passkey it names and
// moves its counter on; failures count against the address as a password's do.
func (a *auth) checkPasskey(r *http.Request, c credential) error {
	key := "addr:" + clientIP(r).String()
	if w := a.wait(key); w > 0 {
		return status{http.StatusTooManyRequests, errors.New("too many failed logins: try again in " + (w.Truncate(time.Second) + time.Second).String())}
	}
	if err := a.assert(r, c); err != nil {
		a.failed(key)
		var st status
		if errors.As(err, &st) {
			return st
		}
		return status{http.StatusUnauthorized, errors.New("passkey not accepted: " + err.Error())}
	}
	a.passed(key)
	return nil
}

func (a *auth) assert(r *http.Request, c credential) error {
	id, origin, err := relyingParty(r)
	if err != nil {
		return err
	}
	cd, err := fromB64(c.Response.ClientDataJSON)
	if err != nil {
		return err
	}
	if err := a.clientData(cd, "get", origin); err != nil {
		return err
	}
	raw, err := fromB64(c.Response.AuthenticatorData)
	sig, err2 := fromB64(c.Response.Signature)
	cred, err3 := fromB64(c.ID)
	if err := errors.Join(err, err2, err3); err != nil {
		return err
	}
	d, err := parseAuthData(raw, id)
	if err != nil {
		return err
	}
	a.mu.Lock() // the counter is read and moved on at once
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.acct.Passkeys, func(k passkey) bool { return k.ID == b64.EncodeToString(cred) })
	if i < 0 {
		return errors.New("an unknown passkey: it may have been removed")
	}
	p := &a.acct.Passkeys[i]
	if uh := c.Response.UserHandle; uh != "" && strings.TrimRight(uh, "=") != a.acct.Handle {
		return errors.New("the passkey is another account's")
	}
	if p.UV && d.flags&flagUV == 0 { // registered verified, it logs in verified
		return errors.New("the user was not verified")
	}
	pub, _, err := coseKey(p.Key)
	if err != nil {
		return err
	}
	h := sha256.Sum256(cd)
	if !verifySig(pub, append(raw[:len(raw):len(raw)], h[:]...), sig) {
		return errors.New("a wrong signature")
	}
	if (d.count != 0 || p.SignCount != 0) && d.count <= p.SignCount { // a counter that stands still: a cloned key
		return errors.New("the signature counter went back")
	}
	p.SignCount = d.count
	a.save()
	return nil
}

// removePasskey forgets the passkey with this id.
func (a *auth) removePasskey(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := len(a.acct.Passkeys)
	a.acct.Passkeys = slices.DeleteFunc(a.acct.Passkeys, func(p passkey) bool { return p.ID == strings.TrimRight(id, "=") })
	if len(a.acct.Passkeys) == n {
		return status{http.StatusNotFound, errors.New("no such passkey")}
	}
	return a.save()
}

// coseKey reads a COSE public key of an algorithm we take.
func coseKey(b []byte) (any, int, error) {
	v, rest, err := cbor(b, 0)
	m, ok := v.(map[any]any)
	if err != nil || !ok || len(rest) != 0 {
		return nil, 0, errors.New("COSE key: not a map")
	}
	kty, _ := m[int64(1)].(int64)
	alg, _ := m[int64(3)].(int64)
	crv, _ := m[int64(-1)].(int64)
	x, _ := m[int64(-2)].([]byte) // RSA's exponent
	y, _ := m[int64(-3)].([]byte)
	n, _ := m[int64(-1)].([]byte) // RSA's modulus
	bad := errors.New("COSE key: an algorithm or key Crew does not take")
	switch {
	case kty == 2 && alg == -7 && crv == 1 && len(x) == 32 && len(y) == 32:
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
		if err != nil {
			return nil, 0, err
		}
		return pub, -7, nil
	case kty == 1 && alg == -8 && crv == 6 && len(x) == ed25519.PublicKeySize:
		return ed25519.PublicKey(x), -8, nil
	case kty == 3 && alg == -257 && len(n) >= 256 && len(x) > 0 && len(x) <= 4:
		e := 0
		for _, c := range x {
			e = e<<8 | int(c)
		}
		if e < 3 || e%2 == 0 {
			return nil, 0, bad
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: e}, -257, nil
	}
	return nil, 0, bad
}

func verifySig(pub any, msg, sig []byte) bool {
	h := sha256.Sum256(msg)
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(k, h[:], sig)
	case ed25519.PublicKey:
		return ed25519.Verify(k, msg, sig)
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(k, crypto.SHA256, h[:], sig) == nil
	}
	return false
}

var errCBOR = errors.New("cbor: cut short")

// cbor decodes one CBOR item off b (RFC 8949, definite lengths: what WebAuthn
// sends) and gives back what follows it. Integers come as int64, byte and
// text strings as []byte and string, arrays as []any, maps as map[any]any.
func cbor(b []byte, depth int) (any, []byte, error) {
	if depth > 8 {
		return nil, nil, errors.New("cbor: nested too deep")
	}
	if len(b) == 0 {
		return nil, nil, errCBOR
	}
	major, info := b[0]>>5, b[0]&31
	b = b[1:]
	n := uint64(info)
	switch {
	case info >= 28:
		return nil, nil, errors.New("cbor: an indefinite length")
	case info >= 24:
		k := 1 << (info - 24)
		if len(b) < k {
			return nil, nil, errCBOR
		}
		n = 0
		for _, c := range b[:k] {
			n = n<<8 | uint64(c)
		}
		b = b[k:]
	}
	switch major {
	case 0, 1:
		if n > math.MaxInt64 {
			return nil, nil, errors.New("cbor: an integer out of range")
		}
		if major == 1 {
			return -1 - int64(n), b, nil
		}
		return int64(n), b, nil
	case 2, 3:
		if n > uint64(len(b)) {
			return nil, nil, errCBOR
		}
		if major == 3 {
			return string(b[:n]), b[n:], nil
		}
		return b[:n:n], b[n:], nil
	case 4, 5:
		if n > uint64(len(b)) { // an item takes a byte at least
			return nil, nil, errCBOR
		}
		var list []any
		m := map[any]any{}
		for range n {
			k, rest, err := cbor(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			if b = rest; major == 4 {
				list = append(list, k)
				continue
			}
			switch k.(type) {
			case int64, string:
			default:
				return nil, nil, errors.New("cbor: a map key neither integer nor text")
			}
			v, rest, err := cbor(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			m[k], b = v, rest
		}
		if major == 4 {
			return list, b, nil
		}
		return m, b, nil
	case 7:
		switch {
		case info == 20 || info == 21:
			return info == 21, b, nil
		case info == 22 || info == 23:
			return nil, b, nil
		}
	}
	return nil, nil, errors.New("cbor: a tag, float or simple value WebAuthn does not send")
}
