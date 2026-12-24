package api

// Notifications on the human's phone when something starts waiting on them:
// a question to them, an agent's permission prompt, a message that names
// them. Standard Web Push: the page subscribes in its settings, and the
// daemon sends to the browser's push service, the payload sealed for that
// device (RFC 8291) and signed with this daemon's VAPID key (RFC 8292). Each
// item goes once, and not while a page of the human's is in sight.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

var b64 = base64.RawURLEncoding

// pushSub is a PushSubscription as the page's toJSON gives it, with the
// page's language and origin.
type pushSub struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	Lang   string `json:"lang,omitempty"`
	Origin string `json:"origin,omitempty"` // the page's: the JWT's subject, which Apple's service wants as a URL
	// The session that turned them on, by its id: ended (signed out, a lost phone's), it takes them along. None for a
	// device signed in by the token.
	Session string `json:"session,omitempty"`
}

// push.json, 0600: the VAPID private key, made at the first subscription, the subscriptions, and what they were told.
type pushFile struct {
	Key  string           `json:"key,omitempty"`
	Subs []pushSub        `json:"subs,omitempty"`
	Sent map[string]int64 `json:"sent,omitzero"` // pusher.sent, {} too: none is a file of a Crew that did not keep it
}

type pusher struct {
	dir    string
	path   string
	store  *store.Store
	again  []time.Duration // when a notice the network or the service did not take goes again
	glance time.Duration   // how long an item that came with a page in sight waits for the page to ask again: it was left just before if it does not
	looked atomic.Int64    // ms: a page of the human last asked who works, which it does only in sight
	looks  atomic.Int64    // how many times one did

	mu   sync.Mutex
	hc   *http.Client
	key  *ecdsa.PrivateKey
	subs []pushSub
	sent map[string]int64   // item → when it went, or was seen: each goes once, a day kept
	hand map[string]bool    // items on their way: a daemon stopped meanwhile leaves them to the next
	bad  map[string]pushBad // endpoint → why the last notice did not get there, until one does
}

type pushBad struct {
	TS  int64  `json:"ts"`
	Why string `json:"why"`
}

// newsFor: how long an open question is news to the phone.
const newsFor = 24 * time.Hour

// presence: a page polls every 2–5 s while in sight; a minute without one is nobody looking.
const presence = time.Minute

// anew: a laptop just awake or a VPN switched is back in seconds, a line that is down in minutes. For an hour, as the
// service keeps one for a phone that is off (TTL): what is not taken by then is old news.
var anew = append([]time.Duration{10 * time.Second, time.Minute, 2 * time.Minute}, slices.Repeat([]time.Duration{5 * time.Minute}, 11)...)

func newPusher(dir string, s *store.Store) *pusher {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true // one kept open is dead after a sleep or a VPN switch, and over HTTP/2 each next push would wait it out in vain
	p := &pusher{dir: dir, path: filepath.Join(dir, "push.json"), store: s, again: anew, glance: 15 * time.Second, hc: &http.Client{Timeout: 15 * time.Second, Transport: tr}, hand: map[string]bool{}, bad: map[string]pushBad{}}
	var f pushFile
	platform.LoadJSON(p.path, &f)
	p.subs, p.sent = f.Subs, f.Sent
	if p.sent == nil { // the questions of before are not known to have gone, and are no news to the update
		p.sent = map[string]int64{}
		for _, a := range s.OpenAsks(s.Owner()) {
			p.sent["ask:"+a.ID] = time.Now().UnixMilli()
		}
	}
	if raw, err := b64.DecodeString(f.Key); err == nil && len(raw) > 0 {
		if p.key, err = ecdsa.ParseRawPrivateKey(elliptic.P256(), raw); err != nil {
			log.Printf("push: %v", err)
		}
	}
	return p
}

// save writes push.json; p.mu is held.
func (p *pusher) save() error {
	var f pushFile
	if p.key != nil {
		raw, _ := p.key.Bytes()
		f.Key = b64.EncodeToString(raw)
	}
	f.Subs, f.Sent = p.subs, p.sent
	return platform.SaveJSON(p.path, f)
}

// publicKey: the VAPID public key the page subscribes with, the key made once.
func (p *pusher) publicKey() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.key == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return "", err
		}
		p.key = k
		if err := p.save(); err != nil {
			p.key = nil
			return "", err
		}
	}
	raw, err := p.key.PublicKey.Bytes()
	return b64.EncodeToString(raw), err
}

// add keeps s in place of the subscription to its endpoint and, on a
// renewal, of the one at old: the browser's new one replaces it.
func (p *pusher) add(s pushSub, old string) error {
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("a push endpoint is an https URL")
	}
	if _, err := subKeys(s); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.key == nil {
		return errors.New("no VAPID key yet: GET /api/push first")
	}
	gone := func(x pushSub) bool { return x.Endpoint == s.Endpoint || old != "" && x.Endpoint == old }
	if i := slices.IndexFunc(p.subs, gone); i >= 0 { // the worker does not know the page's language
		s.Lang, s.Origin = cmp.Or(s.Lang, p.subs[i].Lang), cmp.Or(s.Origin, p.subs[i].Origin)
	}
	kept := slices.DeleteFunc(slices.Clone(p.subs), gone)
	if len(kept) == len(p.subs)-1 && slices.Contains(p.subs, s) {
		return nil // the page's check as it opens: the daemon has it already
	}
	p.subs = append(kept, s)
	return p.save()
}

// failed: why the last notice to each device did not get there.
func (p *pusher) failed() map[string]pushBad {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.bad)
}

func (p *pusher) drop(endpoint string) error {
	return p.dropIf(func(x pushSub) bool { return x.Endpoint == endpoint })
}

func (p *pusher) dropIf(gone func(pushSub) bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.subs)
	if p.subs = slices.DeleteFunc(p.subs, gone); len(p.subs) == n {
		return nil
	}
	return p.save()
}

// sessionEnded: a device signed out, or one the human ended the session of, hears no more of who waits on them.
func (p *pusher) sessionEnded(id string) {
	if err := p.dropIf(func(x pushSub) bool { return x.Session == id }); err != nil {
		log.Printf("push: %v", err)
	}
}

// has: whether a device still takes notifications.
func (p *pusher) has(s pushSub) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(p.subs, func(x pushSub) bool { return x.Endpoint == s.Endpoint })
}

// look: a page of the human is in sight now.
func (p *pusher) look() {
	p.looked.Store(time.Now().UnixMilli())
	p.looks.Add(1)
}

// Abs: a clock set back leaves the last look hours ahead, and nobody looking for that long.
func (p *pusher) inSight() bool {
	return time.Since(time.UnixMilli(p.looked.Load())).Abs() < presence
}

var pushWords = map[string]map[string]string{
	"ru": {"ask": "%s ждёт твоего ответа", "perm": "%s ждёт разрешения", "msg": "%s пишет тебе", "on": "Уведомления Crew включены"},
	"en": {"ask": "%s waits for your answer", "perm": "%s waits for your permission", "msg": "%s wrote to you", "on": "Crew notifications are on"},
}

// notice is what the service worker shows: who waits and where, never what was said.
type notice struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	URL   string `json:"url"`
	Tag   string `json:"tag"`
}

// roomNumber: the hidden name of a room opened by its title alone (crew new), which no page shows either.
var roomNumber = regexp.MustCompile(`^[0-9a-f]{12}$`)

func (p *pusher) noticeFor(lang, what, who, room string) notice {
	words := pushWords[lang]
	if words == nil {
		words = pushWords["ru"]
	}
	n := notice{Title: words[what], URL: "/", Tag: what}
	if who != "" {
		n.Title = fmt.Sprintf(words[what], cmp.Or(fold.LoadPeople(p.dir)[who].Display, who))
	}
	if room != "" {
		n.URL, n.Body = "/"+url.PathEscape(room), room
		for _, r := range p.store.Rooms() {
			if r.Name == room && r.Topic != "" {
				if n.Body = r.Topic; !roomNumber.MatchString(room) {
					n.Body = room + " · " + r.Topic
				}
			}
		}
	}
	return n
}

// notify pushes item to each subscribed device: what (ask, perm, msg) of who
// in room. Once per item, and not when a page was in sight after it came. A push
// that goes later asks waits first: the human may have answered elsewhere since.
func (p *pusher) notify(item, what, who, room string, waits func() bool) {
	now := time.Now().UnixMilli()
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, went := p.sent[item]; went || p.hand[item] {
		return
	}
	maps.DeleteFunc(p.sent, func(_ string, at int64) bool { return now-at > newsFor.Milliseconds() })
	if len(p.subs) == 0 {
		p.sent[item] = now
		return
	}
	p.hand[item] = true
	subs, was, there := slices.Clone(p.subs), p.looks.Load(), p.inSight()
	seen := func() bool { return p.looks.Load() != was }
	go func() {
		if there {
			time.Sleep(p.glance)
		}
		if !there || !seen() && waits() {
			var all sync.WaitGroup
			for _, s := range subs {
				all.Go(func() { p.deliver(s, item, what, who, room, func() bool { return !seen() && p.has(s) && waits() }) })
			}
			all.Wait()
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.hand, item)
		p.sent[item] = now
		if err := p.save(); err != nil {
			log.Printf("push: %v", err)
		}
	}()
}

// deliver sends item's notice to a device, again and again while it does not get there and still is news.
func (p *pusher) deliver(s pushSub, item, what, who, room string, still func() bool) {
	n := p.noticeFor(s.Lang, what, who, room)
	n.Tag = item
	if _, id, _ := strings.Cut(item, ":"); what != "perm" { // a tap opens the very message, in its thread if it was said in one
		n.URL += "?at=" + id
	}
	err := p.try(s, n)
	for _, wait := range p.again {
		if st := (status{}); err == nil || errors.As(err, &st) && st.code < 500 && st.code != http.StatusTooManyRequests {
			return
		}
		if time.Sleep(wait); !still() {
			return
		}
		err = p.try(s, n)
	}
}

// try sends a notice, and notes one that did not go: the page tells, for the switch on it still says on.
func (p *pusher) try(s pushSub, n notice) error {
	err := p.send(s, n)
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.bad, s.Endpoint)
	if err != nil {
		p.bad[s.Endpoint] = pushBad{time.Now().UnixMilli(), err.Error()}
		log.Printf("push: %v", err)
	}
	return err
}

// send delivers one notice to one device; a subscription its service no
// longer knows (404, 410) is dropped.
func (p *pusher) send(s pushSub, n notice) error {
	keys, err := subKeys(s)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(n)
	body, err := encryptPush(payload, keys[0], keys[1], nil, nil)
	if err != nil {
		return err
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil {
		return err
	}
	p.mu.Lock()
	key, hc := p.key, p.hc
	p.mu.Unlock()
	if key == nil {
		return errors.New("no VAPID key")
	}
	sub := s.Origin
	if !strings.HasPrefix(sub, "https://") {
		sub = "mailto:crew@localhost"
	}
	jwt, err := vapidJWT(key, u.Scheme+"://"+u.Host, sub, time.Now().Add(12*time.Hour))
	if err != nil {
		return err
	}
	pub, _ := key.PublicKey.Bytes()
	req, err := http.NewRequest(http.MethodPost, s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+b64.EncodeToString(pub))
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", "3600") // an hour on a phone that is off; later it is old news
	req.Header.Set("Urgency", "high")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var why bytes.Buffer
	why.ReadFrom(http.MaxBytesReader(nil, resp.Body, 1<<10))
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return status{resp.StatusCode, errors.Join(fmt.Errorf("%s: %s, subscription dropped", u.Host, resp.Status), p.drop(s.Endpoint))}
	case resp.StatusCode >= 300:
		return status{resp.StatusCode, fmt.Errorf("%s: %s %s", u.Host, resp.Status, strings.TrimSpace(why.String()))}
	}
	return nil
}

func subKeys(s pushSub) ([2][]byte, error) {
	ua, err1 := b64.DecodeString(strings.TrimRight(s.Keys.P256dh, "="))
	auth, err2 := b64.DecodeString(strings.TrimRight(s.Keys.Auth, "="))
	if err1 != nil || err2 != nil || len(ua) != 65 || len(auth) != 16 {
		return [2][]byte{}, errors.New("a subscription's keys: p256dh, a P-256 point, and auth, 16 bytes, in base64url")
	}
	return [2][]byte{ua, auth}, nil
}

// encryptPush seals payload for a device (RFC 8291): a key agreed between
// an ephemeral one (as) and the device's p256dh (ua), mixed with its auth
// secret, makes one aes128gcm record (RFC 8188). as and salt are fresh
// unless a test gives them.
func encryptPush(payload, ua, auth []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	uaKey, err := ecdh.P256().NewPublicKey(ua)
	if err != nil {
		return nil, err
	}
	if as == nil {
		if as, err = ecdh.P256().GenerateKey(rand.Reader); err != nil {
			return nil, err
		}
	}
	if salt == nil {
		salt = make([]byte, 16)
		rand.Read(salt)
	}
	secret, err := as.ECDH(uaKey)
	if err != nil {
		return nil, err
	}
	asPub := as.PublicKey().Bytes()
	cek, nonce, err := pushKeys(secret, auth, salt, ua, asPub)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	head := append(slices.Clone(salt), 0, 0, 0x10, 0, byte(len(asPub))) // record size 4096, then the key's length
	head = append(head, asPub...)
	return gcm.Seal(head, nonce, append(slices.Clone(payload), 2), nil), nil // 2: the last record, unpadded
}

// pushKeys derives the content key and nonce both sides of RFC 8291 share.
func pushKeys(secret, auth, salt, ua, as []byte) (cek, nonce []byte, err error) {
	ikm, err := hkdf.Key(sha256.New, secret, auth, "WebPush: info\x00"+string(ua)+string(as), 32)
	if err != nil {
		return nil, nil, err
	}
	if cek, err = hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16); err != nil {
		return nil, nil, err
	}
	nonce, err = hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	return cek, nonce, err
}

// vapidJWT signs who sends (RFC 8292): the push service's origin, until when, and a contact.
func vapidJWT(key *ecdsa.PrivateKey, aud, sub string, exp time.Time) (string, error) {
	claims, _ := json.Marshal(map[string]any{"aud": aud, "exp": exp.Unix(), "sub": sub})
	in := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	h := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + b64.EncodeToString(sig), nil
}

// watch pushes what the store's entries start waiting on the human: a
// question the page counts as theirs (OpenAsks), a message naming them of an
// agent or of another person; not in a room they muted. A message older than ten
// minutes — another device's, synced late — is old news; a question is not, for
// a day, while it is open. The last entries of before go through it again: a
// daemon stopped before it told of them left them to this one.
func (p *pusher) watch(ctx context.Context) {
	s := p.store
	pos := max(1000, s.Pos()) - 1000
	for ctx.Err() == nil {
		backlog, sb := s.Subscribe(store.Filter{}, pos) // no name: nobody's mailbox or presence is touched
		for _, v := range backlog {
			pos = v.Pos
			p.entry(v)
		}
	loop:
		for {
			select {
			case v, ok := <-sb.C:
				if !ok { // fell behind: again from the last one
					break loop
				}
				pos = v.Pos
				p.entry(v)
			case <-ctx.Done():
				break loop
			}
		}
		s.Unsubscribe(sb)
	}
}

func (p *pusher) entry(v store.View) {
	age := time.Since(time.UnixMilli(v.TS))
	if v.Kind != "ask" && v.Kind != "msg" || v.Kind == "msg" && age > 10*time.Minute || age > newsFor {
		return
	}
	s := p.store
	human := func(n string) bool { return n == s.Owner() || slices.Contains(s.PersonNames(), n) }
	if human(v.From) {
		return
	}
	muted := func() bool {
		return slices.ContainsFunc(s.Rooms(), func(r store.RoomInfo) bool { return r.Name == v.Room && r.Muted })
	}
	switch v.Kind {
	case "ask":
		waits := func() bool {
			return slices.ContainsFunc(s.OpenAsks(s.Owner()), func(a store.AskView) bool { return a.ID == v.ID }) && !muted()
		}
		if waits() {
			p.notify("ask:"+v.ID, "ask", v.From, v.Room, waits)
		}
	case "msg":
		var b fold.MsgBody
		if json.Unmarshal(v.Body, &b) == nil && slices.ContainsFunc(b.To, human) && slices.Contains([]string{"agent", "human"}, s.KindOf(v.From)) && !muted() {
			p.notify("msg:"+v.ID, "msg", v.From, v.Room, func() bool { return !muted() })
		}
	}
}

// asking: an agent waits on a permission prompt (crew asking), in the room it is responsible for, while waits says so.
func (p *pusher) asking(name string, at int64, waits func() bool) {
	room := ""
	for _, r := range p.store.Rooms() {
		if r.Responsible == name && !r.Archived {
			room = r.Name
			break
		}
	}
	p.notify(fmt.Sprintf("perm:%s:%d", name, at), "perm", name, room, waits)
}

// The page as an app a phone keeps on its home screen: Web Push reaches an
// iPhone only there. The manifest is public, so installing never fails on a
// cookie; a signed-in page's starts at its login link, as a home-screen app
// keeps cookies of its own.
func serveManifest(w http.ResponseWriter, start string) {
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{
		"name": "Crew", "short_name": "Crew", "id": "/", "start_url": start, "scope": "/", "display": "standalone",
		"background_color": "#151515", "theme_color": "#151515", // the splash and the bars dark, as the page mostly is
		"icons": []map[string]string{{"src": "/icon.png", "sizes": "512x512", "type": "image/png", "purpose": "any maskable"}},
	})
}

func serveStatic(typ string, b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", typ)
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	}
}
