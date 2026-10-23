package main

import (
	"github.com/rasa04/crew/internal/client"

	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// pair starts two daemons; b listens, a dials it.
func pair(t *testing.T) (a, b *daemon, ca, cb *client.Client) {
	t.Helper()
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	dirs := make([]string, 2)
	pubs := make([]string, 2)
	for i := range dirs {
		d, err := os.MkdirTemp("", "vs")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		s, err := store.Open(d, store.Trust{})
		if err != nil {
			t.Fatal(err)
		}
		dirs[i], pubs[i] = d, s.OwnerKey()
	}
	if err := savePeers(dirs[1], peerConfig{Listen: "127.0.0.1:0", Allow: []string{pubs[0]}}); err != nil {
		t.Fatal(err)
	}
	b, err := startDaemon(dirs[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.close)
	if err := savePeers(dirs[0], peerConfig{Dial: []peerDial{{Addr: b.peerAddr, Pub: pubs[1]}}}); err != nil {
		t.Fatal(err)
	}
	a, err = startDaemon(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	if ca, err = client.Dial(dirs[0]); err != nil {
		t.Fatal(err)
	}
	if cb, err = client.Dial(dirs[1]); err != nil {
		t.Fatal(err)
	}
	return a, b, ca, cb
}

func TestTwoDevicesSync(t *testing.T) {
	a, b, ca, cb := pair(t)

	// Written on a before b ever heard of the room, and after the link is up.
	if _, err := ca.Write("", "r1", "msg", fold.MsgBody{Text: "from a"}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "a's message on b", func() bool { return strings.Contains(storetest.Texts(b.store, "r1"), "from a") })
	if _, err := cb.Write("", "r1", "msg", fold.MsgBody{Text: "from b"}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "b's message on a", func() bool { return strings.Contains(storetest.Texts(a.store, "r1"), "from b") })
	if storetest.Texts(a.store, "r1") != storetest.Texts(b.store, "r1") {
		t.Fatalf("rooms differ:\na: %s\nb: %s", storetest.Texts(a.store, "r1"), storetest.Texts(b.store, "r1"))
	}

	// An agent on a is woken by a mention written on b.
	var j struct{ Pos uint64 }
	if err := ca.Post("/api/join", map[string]string{"name": "bot"}, &j); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Write("bot", "r1", "msg", fold.MsgBody{Text: "bot here"}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "bot known on b", func() bool { return b.store.Pos() > 0 && strings.Contains(storetest.Texts(b.store, "r1"), "bot here") })
	got, pos := make(chan []store.View, 1), a.store.Pos() // read before b writes: the ping comes after it
	go func() {
		vs, _ := ca.Wait(store.Filter{For: "bot"}, pos, 5)
		got <- vs
	}()
	if _, err := cb.Write("", "r1", "msg", fold.MsgBody{Text: "@bot ping from b"}); err != nil {
		t.Fatal(err)
	}
	select {
	case vs := <-got:
		if len(vs) != 1 || !strings.Contains(string(vs[0].Body), "ping from b") {
			t.Fatalf("bot got %+v", vs)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("bot on a was not woken by b")
	}

	// A lease taken on both sides at once settles on one holder everywhere.
	ca.Write("", "stand", "lease", fold.LeaseBody{Op: "take", TTL: 600})
	cb.Write("", "stand", "lease", fold.LeaseBody{Op: "take", TTL: 600})
	holder := func(s *store.Store) string {
		st, err := s.RoomState("stand", 1)
		if err != nil || len(st.Leases) != 1 {
			return ""
		}
		return fmt.Sprintf("%s until %d", st.Leases[0].Holder, st.Leases[0].Until)
	}
	storetest.Eventually(t, "same lease holder on both", func() bool { h := holder(a.store); return h != "" && h == holder(b.store) })

	// b keeps the room on disk, not only in memory.
	if _, err := os.Stat(filepath.Join(b.dir, "rooms", journal.RoomID("r1"))); err != nil {
		t.Fatal(err)
	}
}

// Two peers reading one feed at once only read it: the stored lines stay
// as they are (go test -race).
func TestFeedServedToPeersAtOnce(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	storetest.MustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "x"})
	mux := (&daemon{store: s, dir: dir}).peerRoutes()
	url := "/peer/feed?room=" + journal.RoomID("r1") + "&author=" + s.OwnerKey() + "&after=0"
	want := len(s.FeedAfter(journal.RoomID("r1"), s.OwnerKey(), 0, peerBatch))
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
			if n := bytes.Count(w.Body.Bytes(), []byte{'\n'}); n != want || want == 0 {
				t.Errorf("%d lines: %s", n, w.Body)
			}
		})
	}
	wg.Wait()
}

func TestDialerChecksThePeersKey(t *testing.T) {
	a, b, _, _ := pair(t)
	p := &peerClient{s: a.store, dir: a.dir, conf: peerDial{Addr: b.peerAddr, Pub: a.store.OwnerKey()}, hc: &http.Client{Timeout: 5 * time.Second}}
	err := p.syncOnce(t.Context(), func(func(*peerState)) {})
	if err == nil || !strings.Contains(err.Error(), "does not hold the key") {
		t.Fatalf("err = %v", err)
	}
}

func TestPeerListenRetriesUntilTheAddressIsThere(t *testing.T) {
	listenRetry = 50 * time.Millisecond
	busy, err := net.Listen("tcp", "127.0.0.1:0") // the address is not ours yet, as at boot
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := os.MkdirTemp("", "vl")
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", "alice")
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	if err := savePeers(dir, peerConfig{Listen: busy.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	d, err := startDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	busy.Close()
	storetest.Eventually(t, "the peer listener", func() bool {
		c, err := net.Dial("tcp", busy.Addr().String())
		if err == nil {
			c.Close()
		}
		return err == nil
	})
}

// A dialer back with a backlog longer than one batch pushes all of it.
func TestCatchUpPushesEveryBatch(t *testing.T) {
	store.FeedBytes = 4 * journal.MaxBody // a few posts span several batches
	t.Cleanup(func() { store.FeedBytes = store.MaxPeerBody / 2 })
	a, b, _, _ := pair(t)
	a.close()
	s := storetest.Open(t, a.dir)
	long := fold.MsgBody{Text: strings.Repeat("x", journal.MaxBody-100), To: []string{"all"}}
	for range store.FeedBytes/journal.MaxBody + 10 {
		storetest.MustPost(t, s, "", "r", "msg", long)
	}
	a, err := startDaemon(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	want := fmt.Sprint(s.Heads())
	storetest.Eventually(t, "the whole backlog on b", func() bool { return fmt.Sprint(b.store.Heads()) == want })
}

// A catch-up of more than a listener's buffer from one peer does not cut the
// sync with it: its own entries are left out of its listener.
func TestCatchUpFromAPeerSkipsItsListener(t *testing.T) {
	a := storetest.Open(t, t.TempDir())
	b := storetest.Open(t, t.TempDir())
	for i := range 300 {
		storetest.MustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: fmt.Sprint(i)})
	}
	_, sb := b.Subscribe(store.Filter{Skip: "peer"}, b.Pos())
	defer b.Unsubscribe(sb)
	if _, err := b.Ingest(a.FeedAfter(journal.RoomID("r1"), a.OwnerKey(), 0, 1000), "peer"); err != nil {
		t.Fatal(err)
	}
	select {
	case v, ok := <-sb.C:
		t.Fatalf("the peer's own entries reached its listener: %v %v", ok, v.Kind)
	default:
	}
}

// Devices sync over Tailscale or within the machine, never a plain network.
func TestOnTailnet(t *testing.T) {
	for addr, want := range map[string]bool{
		"100.66.245.28:7879":         true, // a tailnet IP
		"[fd7a:115c:a1e0::1]:7879":   true, // a tailnet IPv6
		"127.0.0.1:7879":             true, // this machine
		"[::1]:7879":                 true,
		"[::ffff:100.92.241.86]:443": true,  // v4-mapped tailnet
		"192.168.1.20:7879":          false, // a home network
		"10.13.242.31:7879":          false, // an office network
		"100.128.0.1:7879":           false, // just past CGNAT
		"8.8.8.8:443":                false,
		"pc:7879":                    false, // a name, not yet resolved: the dialer checks the IP it resolves to
	} {
		if got := onTailnet(addr); got != want {
			t.Errorf("onTailnet(%s) = %v, want %v", addr, got, want)
		}
	}
	if err := dialTailnet("tcp", "192.168.1.20:7879", nil); err == nil || !strings.Contains(err.Error(), "Tailscale") {
		t.Errorf("a LAN peer dialled: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/peer/heads", nil)
	req.RemoteAddr = "192.168.1.20:51000"
	onlyTailnet(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a LAN peer got through") })).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a LAN peer: %d, want 403", rec.Code)
	}
}

// A known key's large body gets time by its size; a body of unknown size keeps
// the server's read limit.
func TestPeerBodyGetsTimeBySize(t *testing.T) {
	defer func(r time.Duration, s int64) { peerRead, slowLink = r, s }(peerRead, slowLink)
	peerRead, slowLink = 150*time.Millisecond, 1000 // 600 bytes: 600 ms
	pub, priv, _ := ed25519.GenerateKey(nil)
	pubHex := hex.EncodeToString(pub)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	srv := httptest.NewUnstartedServer(peerAuth(ok, func(k string) (*scope, bool) { return nil, k == pubHex }))
	srv.Config.ReadTimeout = peerRead
	srv.Start()
	defer srv.Close()
	body := bytes.Repeat([]byte("x"), 600)
	send := func(sized bool) error {
		pr, pw := io.Pipe()
		go func() { pw.Write(body[:300]); time.Sleep(400 * time.Millisecond); pw.Write(body[300:]); pw.Close() }()
		req, _ := http.NewRequest("PUT", srv.URL+"/peer/blob/f", pr)
		if sized {
			req.ContentLength = int64(len(body))
		}
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		setHeader(req.Header, "Key", pubHex, false)
		setHeader(req.Header, "Time", ts, false)
		setHeader(req.Header, "Sig", hex.EncodeToString(ed25519.Sign(priv, requestDigest("PUT", req.URL.RequestURI(), ts, body))), false)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}
	if err := send(true); err != nil {
		t.Fatalf("a sized body slower than the server's limit: %v", err)
	}
	if err := send(false); err == nil {
		t.Fatal("a body of unknown size got past the server's read limit")
	}
}

// oldListener answers as a build from before the rename: Veche-* alone, no build told.
type oldListener struct{ http.ResponseWriter }

func (w oldListener) strip()                      { w.Header().Del("Crew-Sig"); w.Header().Del("Crew-Build") }
func (w oldListener) WriteHeader(code int)        { w.strip(); w.ResponseWriter.WriteHeader(code) }
func (w oldListener) Write(b []byte) (int, error) { w.strip(); return w.ResponseWriter.Write(b) }
func (w oldListener) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Veche-* headers go only to a peer that has not told its build: a new pair
// drops them once the heads answer told it, a pair with an old build keeps them
// both ways.
func TestVecheHeadersOnlyForPeersThatDoNotTellTheirBuild(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir) // dials
	b := storetest.Open(t, bDir) // listens
	routes := peerAuth((&daemon{store: b, dir: bDir}).peerRoutes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })

	// The listener's heads answer to an old dialer, which sends Veche-* alone and no build.
	for _, told := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/peer/heads", nil)
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		pub, sig := a.Sign(requestDigest(http.MethodGet, "/peer/heads", ts, nil))
		req.Header.Set("Veche-Key", pub)
		req.Header.Set("Veche-Time", ts)
		req.Header.Set("Veche-Sig", hex.EncodeToString(sig))
		if told {
			req.Header.Set("Crew-Build", "v1")
		}
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		if h := w.Header(); w.Code != http.StatusOK || (h.Get("Veche-Sig") != "") == told || h.Get("Crew-Sig") == "" || h.Get("Crew-Build") != build {
			t.Fatalf("dialer told its build %v: %d %v", told, w.Code, h)
		}
	}

	// The dialer, to a new listener and to an old one, which reads Veche-* alone.
	for _, old := range []bool{false, true} {
		var mu sync.Mutex
		var veche []bool // whether each request carried Veche-*
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			veche = append(veche, r.Header.Get("Veche-Key") != "")
			mu.Unlock()
			if old {
				for k := range r.Header {
					if strings.HasPrefix(k, "Crew-") {
						r.Header.Del(k)
					}
				}
				w = oldListener{w}
			}
			routes.ServeHTTP(w, r)
		}))
		text := fmt.Sprint("old listener ", old)
		storetest.MustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: text})
		var st peerState
		p := &peerClient{s: a, dir: aDir, conf: peerDial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()}, hc: &http.Client{}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { p.syncOnce(ctx, func(f func(*peerState)) { mu.Lock(); f(&st); mu.Unlock() }); close(done) }()
		storetest.Eventually(t, "a's entry on b", func() bool { return strings.Contains(storetest.Texts(b, "r1"), text) })
		cancel()
		<-done
		srv.Close()
		mu.Lock()
		// The heads request goes before the build is known; the push after it.
		if len(veche) < 2 || !veche[0] || slices.Contains(veche[1:], !old) {
			t.Fatalf("old listener %v: Veche-* on requests %v", old, veche)
		}
		if want := map[bool]string{false: build, true: ""}[old]; st.Build != want {
			t.Fatalf("old listener %v: build %q, want %q", old, st.Build, want)
		}
		mu.Unlock()
	}
}
