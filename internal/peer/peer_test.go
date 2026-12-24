package peer

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/golden"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// Two peers reading one feed at once only read it: the stored lines stay
// as they are (go test -race).
func TestFeedServedToPeersAtOnce(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	storetest.MustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "x"})
	mux := New(s, dir).routes()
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

// What is written while a device asks for the heads reaches it: by them, or by the stream that goes on from their pos.
func TestHeadsMissNothingWrittenMeanwhile(t *testing.T) {
	dir := t.TempDir()
	s := storetest.Open(t, dir)
	storetest.MustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: "x"})
	mux := New(s, dir).routes()
	ctx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				storetest.TryPost(s, "", "r1", "msg", fold.MsgBody{Text: "y"})
			}
		})
	}
	for ctx.Err() == nil {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/peer/heads", nil))
		var out struct {
			Pos   uint64
			Heads map[string]map[string]uint64
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if had := out.Heads[journal.RoomID("r1")][s.OwnerKey()]; had < out.Pos {
			stop()
			t.Fatalf("the heads hold %d entries, the stream starts after %d", had, out.Pos)
		}
	}
}

// A dialer checks it reached the key it meant to before it pushes anything.
func TestDialerChecksThePeersKey(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir)
	b := storetest.Open(t, bDir)
	srv := httptest.NewServer(peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() }))
	defer srv.Close()
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: a.OwnerKey()}, hc: &http.Client{Timeout: 5 * time.Second}}
	err := p.syncOnce(t.Context(), func(func(*State)) {})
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
	dir := t.TempDir()
	if err := SaveConfig(dir, Config{Listen: busy.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	n := New(storetest.Open(t, dir), dir)
	if err := n.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	busy.Close()
	storetest.Eventually(t, "the peer listener", func() bool {
		c, err := net.Dial("tcp", busy.Addr().String())
		if err == nil {
			c.Close()
		}
		return err == nil
	})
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
		if got := OnTailnet(addr); got != want {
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

// Two devices with their clocks apart do not sync, and the page shows this answer: it says by how much, and what to do.
func TestClocksApartSayByHowMuch(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	r := httptest.NewRequest("GET", "/peer/heads", nil)
	r.Header.Set("Crew-Key", hex.EncodeToString(pub))
	r.Header.Set("Crew-Time", strconv.FormatInt(time.Now().Add(10*time.Minute).UnixMilli(), 10))
	w := httptest.NewRecorder()
	peerAuth(http.NotFoundHandler(), func(string) (*scope, bool) { return nil, true }).ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "clocks are 10m0s apart: set the time") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// A known key's large body gets time by its size; a body of unknown size keeps
// the server's read limit.
func TestPeerBodyGetsTimeBySize(t *testing.T) {
	defer func(r time.Duration, s int64) { peerRead, slowLink = r, s }(peerRead, slowLink)
	peerRead, slowLink = 500*time.Millisecond, 300 // 600 bytes: 2 s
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
		go func() { pw.Write(body[:300]); time.Sleep(time.Second); pw.Write(body[300:]); pw.Close() }()
		req, _ := http.NewRequest("PUT", srv.URL+"/peer/blob/f", pr)
		if sized {
			req.ContentLength = int64(len(body))
		}
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		req.Header.Set("Crew-Key", pubHex)
		req.Header.Set("Crew-Time", ts)
		req.Header.Set("Crew-Sig", hex.EncodeToString(ed25519.Sign(priv, requestDigest("PUT", req.URL.RequestURI(), ts, body))))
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

// A file a round brought the entry of but not the file itself (a full disk)
// is fetched at the start of the next round.
func TestMissedFileIsFetchedNextRound(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir) // dials
	b := storetest.Open(t, bDir) // listens
	files, err := blob.Attach(bDir, []string{writeTemp(t, "shot.png", "pixels")})
	if err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, b, "", "r1", "msg", fold.MsgBody{Text: "look", Files: files})
	if _, err := a.Ingest(storetest.Lines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	file := files[0].Sha + ".png"
	if blob.Has(aDir, file) {
		t.Fatal("the file came with its entry")
	}
	srv := httptest.NewServer(peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()}, hc: &http.Client{}}
	go func() { p.syncOnce(ctx, func(func(*State)) {}); close(done) }()
	storetest.Eventually(t, "the file fetched in the next round", func() bool { return blob.Has(aDir, file) })
}

// devices: two of one person's, each holding the other's agents for its own.
func devices(t *testing.T) (a, b *store.Store, aDir, bDir string) {
	aDir, bDir = t.TempDir(), t.TempDir()
	a, b = storetest.Open(t, aDir), storetest.Open(t, bDir)
	ka, kb := a.OwnerKey(), b.OwnerKey()
	a.Close()
	b.Close()
	a, _ = store.Open(aDir, store.Trust{Devices: []string{kb}})
	b, _ = store.Open(bDir, store.Trust{Devices: []string{ka}})
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b, aDir, bDir
}

// After a time apart an agent's words reach the other device under its name, both ways: who it is stands in its
// person's own feed, and an agent's feed that came before that woke the other device's agents with a key for a name.
func TestAgentsNamesComeBeforeTheirWords(t *testing.T) {
	a, b, aDir, bDir := devices(t)
	ka, kb := a.OwnerKey(), b.OwnerKey()
	for _, d := range []struct {
		s    *store.Store
		name string
	}{{a, "ann"}, {b, "bot"}} {
		for i := range 8 {
			if _, err := d.s.Join(fmt.Sprint(d.name, i)); err != nil {
				t.Fatal(err)
			}
			storetest.MustPost(t, d.s, fmt.Sprint(d.name, i), "r1", "msg", fold.MsgBody{Text: "hi"})
		}
	}
	_, atA := a.Subscribe(store.Filter{Room: "r1"}, a.Pos())
	_, atB := b.Subscribe(store.Filter{Room: "r1"}, b.Pos())
	srv := httptest.NewServer(peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == ka }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: kb}, hc: &http.Client{}}
	go func() { p.syncOnce(ctx, func(func(*State)) {}); close(done) }()
	for where, sb := range map[string]*store.Sub{"bot": atA, "ann": atB} {
		for n := 0; n < 8; {
			select {
			case v := <-sb.C:
				if v.Kind == "msg" && strings.Contains(string(v.Body), "hi") {
					if n++; !strings.HasPrefix(v.From, where) {
						t.Errorf("%s0-7 on the other device: one is called %s", where, v.From)
					}
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("%d of 8 of %s's came", n, where)
			}
		}
	}
}

// A device that takes the entries and not the people is no healthy one: a name given on one stays unseen on the other, and
// both said «in sync». Its state says what lags, until it passes.
func TestPeopleThatDoNotSyncAreSaid(t *testing.T) {
	defer func(d time.Duration) { peopleEvery = d }(peopleEvery)
	peopleEvery = 20 * time.Millisecond
	aDir, bDir := t.TempDir(), t.TempDir()
	a, b := storetest.Open(t, aDir), storetest.Open(t, bDir)
	var full atomic.Bool
	full.Store(true)
	h := peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if full.Load() && r.URL.Path == "/peer/people" {
			http.Error(w, "no space left on device", http.StatusInternalServerError)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	var mu sync.Mutex
	var st State
	said := func() string { mu.Lock(); defer mu.Unlock(); return st.Error }
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()}, hc: &http.Client{}}
	go func() { p.syncOnce(ctx, func(f func(*State)) { mu.Lock(); f(&st); mu.Unlock() }); close(done) }()
	storetest.Eventually(t, "what lags said", func() bool {
		return strings.HasPrefix(said(), "names, pictures and rights lag: ") && strings.Contains(said(), "no space left")
	})
	full.Store(false)
	storetest.Eventually(t, "and taken back", func() bool { return said() == "" })
}

func writeTemp(t *testing.T, name, data string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A file the listener lacks reaches it from the dialer within a round: the
// heads answer names it and the dialer puts it, of the rooms its dial carries
// only.
func TestListenerGetsItsMissingFileFromTheDialer(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir) // dials, carrying r1 alone
	b := storetest.Open(t, bDir) // listens
	var files []string
	for _, room := range []string{"r1", "r2"} {
		refs, err := blob.Attach(aDir, []string{writeTemp(t, room+".png", room)})
		if err != nil {
			t.Fatal(err)
		}
		storetest.MustPost(t, a, "", room, "msg", fold.MsgBody{Files: refs})
		files = append(files, blob.File(refs[0].Sha, refs[0].Name))
	}
	// The entries reached b from a device that lacked their files.
	if _, err := b.Ingest(storetest.Lines(a), "peer"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() }))
	defer srv.Close()
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey(), Room: "r1"}, hc: &http.Client{}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	var caughtUp atomic.Bool
	go func() {
		p.syncOnce(ctx, func(f func(*State)) {
			var st State
			if f(&st); st.Connected {
				caughtUp.Store(true)
			}
		})
		close(done)
	}()
	storetest.Eventually(t, "r1's file on b", func() bool { return caughtUp.Load() && blob.Has(bDir, files[0]) })
	if blob.Has(bDir, files[1]) {
		t.Fatal("a file of a room the dial does not carry went to the listener")
	}
}

// A host that answers for the room of its invite with another room's entries opens no room in the guest's Crew, and says
// nothing in one of theirs: the catch-up takes what the live stream takes.
func TestHostBringsNoOtherRoom(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir) // a guest, by an invite to r1
	b := storetest.Open(t, bDir)
	for _, room := range []string{"r1", "r2"} {
		storetest.MustPost(t, b, "", room, "msg", fold.MsgBody{Text: "hi"})
	}
	honest := New(b, bDir).routes()
	srv := httptest.NewServer(peerAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		honest.ServeHTTP(w, r)
		if r.URL.Path == "/peer/feed" {
			for _, l := range b.FeedAfter(journal.RoomID("r2"), b.OwnerKey(), 0, peerBatch) {
				w.Write(append(bytes.Clone(l), '\n'))
			}
		}
	}), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() }))
	defer srv.Close()
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey(), Room: "r1"}, hc: &http.Client{}}
	ctx, cancel := context.WithCancel(t.Context())
	p.syncOnce(ctx, func(f func(*State)) {
		var st State
		if f(&st); st.Connected { // caught up
			cancel()
		}
	})
	if h := a.Heads(); len(h[journal.RoomID("r1")]) == 0 || len(h[journal.RoomID("r2")]) != 0 {
		t.Fatalf("the invite to r1 brought %v", h)
	}
}

// A guest's key asking the host for its people is refused: people.json and
// rights go between one's own devices.
func TestGuestGetsNoPeople(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir) // a guest
	b := storetest.Open(t, bDir) // its host
	eva := "Ева"
	fold.SetPerson(bDir, "eva", nil, &eva, nil, nil)
	b.SaveRights(fold.Rights{Card: map[string][]string{"ai": {"auditor"}}})
	n := New(b, bDir)
	n.guests = []Guest{{Pub: a.OwnerKey(), Room: "r1"}}
	srv := httptest.NewServer(n.GuestHandler())
	defer srv.Close()
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()}, hc: &http.Client{}}
	if err := p.people(t.Context()); err == nil || len(fold.LoadPeople(aDir)) != 0 || len(fold.RightsVersions(aDir)) != 0 {
		t.Fatalf("a guest got the host's people: %v", err)
	}
}

// peers.json read and written again comes out as it was: no field renamed,
// dropped or added.
func TestSettingsRoundTrip(t *testing.T) {
	golden.RoundTrip(t, "peers.json", &Config{})
}

// listening starts a node, on a store of its own, that listens for its devices.
func listening(t *testing.T, addr string) *Node {
	t.Helper()
	dir := t.TempDir()
	if err := SaveConfig(dir, Config{Listen: addr}); err != nil {
		t.Fatal(err)
	}
	n := New(storetest.Open(t, dir), dir)
	if err := n.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n
}

// joiner: a device of its own that joins by a code.
func joiner(t *testing.T) *Node {
	dir := t.TempDir()
	return New(storetest.Open(t, dir), dir)
}

// A device's code works once, and only within its time.
func TestDeviceCodeWorksOnceInItsTime(t *testing.T) {
	a := listening(t, "127.0.0.1:0")
	code, err := a.InviteDevice()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := joiner(t).JoinDevice(code); err != nil {
		t.Fatal(err)
	}
	if _, err := joiner(t).JoinDevice(code); err == nil || !strings.Contains(err.Error(), "used or ran out") {
		t.Fatalf("the code again: %v", err)
	}
	if code, err = a.InviteDevice(); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.now = func() time.Time { return time.Now().Add(deviceTTL + time.Second) }
	a.mu.Unlock()
	if _, err := joiner(t).JoinDevice(code); err == nil || !strings.Contains(err.Error(), "used or ran out") {
		t.Fatalf("a code past its time: %v", err)
	}
}

// A joining device takes only the key its code names: one answering with
// another is refused, and nothing is saved.
func TestDeviceJoinChecksTheInvitersKey(t *testing.T) {
	code, err := listening(t, "127.0.0.1:0").InviteDevice()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := decode(devicePrefix, code)
	c.Pub = strings.Repeat("b", 64)
	b := joiner(t)
	if _, err := b.JoinDevice(encode(devicePrefix, c)); err == nil || !strings.Contains(err.Error(), "does not hold the key") {
		t.Fatalf("join: %v", err)
	}
	if cfg, _ := LoadConfig(b.dir); len(cfg.Dial)+len(cfg.Allow) > 0 {
		t.Fatalf("saved %+v", cfg)
	}
}

// A device that does not listen gives no code, but the command to listen
// with; one that listens on all gives its tailnet addresses alone.
func TestDeviceInviteNeedsATailnetListener(t *testing.T) {
	if _, err := joiner(t).InviteDevice(); err == nil || !strings.Contains(err.Error(), "run crew peer listen ") || !strings.Contains(err.Error(), ":7879 first") {
		t.Fatalf("no listener: %v", err)
	}
	code, err := listening(t, ":0").InviteDevice()
	if err != nil { // this machine is not on Tailscale
		if !strings.Contains(err.Error(), "no tailnet address") {
			t.Fatal(err)
		}
		return
	}
	c, _ := decode(devicePrefix, code)
	for _, a := range c.Addrs {
		if ap := netip.MustParseAddrPort(a); !tailscale(ap.Addr()) {
			t.Errorf("%s in the code", a)
		}
	}
}

// A guest of two rooms let out of one hears no more of it at once, on the
// stream they had open too; the other room goes on.
func TestGuestLetOutOfOneRoomHearsNoMoreOfIt(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a := storetest.Open(t, aDir) // a guest
	b := storetest.Open(t, bDir) // its host
	n := New(b, bDir)
	bot, _ := a.Join("bot")
	for _, room := range []string{"r1", "r2"} {
		storetest.MustPost(t, b, "", room, "msg", fold.MsgBody{Text: "hi"})
		if err := n.AddGuest(Guest{Pub: a.OwnerKey(), Agent: bot, Room: room}); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(n.GuestHandler())
	defer srv.Close()
	p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()}, hc: &http.Client{}}
	resp, err := p.do(t.Context(), http.MethodGet, "/peer/stream?after=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make(chan string, 16)
	go func() {
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			if l, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				got <- l
			}
		}
		close(got)
	}()
	next := func(want string) string {
		for {
			select {
			case l, ok := <-got:
				if !ok {
					t.Fatalf("the stream ended before %q", want)
				}
				if strings.Contains(l, want) || strings.Contains(l, "secret") {
					return l
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("no %q on the stream", want)
			}
		}
	}
	storetest.MustPost(t, b, "", "r1", "msg", fold.MsgBody{Text: "both in"})
	next("both in")
	if err := n.DropGuest("r1", bot); err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, b, "", "r1", "msg", fold.MsgBody{Text: "secret"})
	storetest.MustPost(t, b, "", "r2", "msg", fold.MsgBody{Text: "still in"})
	if l := next("still in"); strings.Contains(l, "secret") {
		t.Fatalf("the guest heard the room they were let out of: %s", l)
	}
}

// What a guest signs for one host opens nothing at another who let them in too: a host that plays the guest's request on
// to it had its rooms. A request from a crew that does not name its peer yet is served as before.
func TestGuestsRequestIsForOneHostAlone(t *testing.T) {
	guest := storetest.Open(t, t.TempDir())
	host := func(room string) (*store.Store, *httptest.Server) {
		dir := t.TempDir()
		s := storetest.Open(t, dir)
		storetest.MustPost(t, s, "", room, "msg", fold.MsgBody{Text: "words of " + room})
		n := New(s, dir)
		n.guests = []Guest{{Pub: guest.OwnerKey(), Room: room}}
		srv := httptest.NewServer(n.GuestHandler())
		t.Cleanup(srv.Close)
		return s, srv
	}
	other, srv := host("r2")
	ask := func(uri string, h http.Header) string {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond) // a stream has no end of its own
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+uri, nil)
		req.Header = h.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	var got string
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = ask(r.URL.RequestURI(), r.Header) }))
	defer evil.Close()
	dial := func(pub string) {
		p := &peerClient{s: guest, conf: Dial{Addr: evil.Listener.Addr().String(), Pub: pub, Room: "r1"}, hc: &http.Client{}}
		resp, err := p.do(t.Context(), http.MethodGet, "/peer/stream?after=0", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if dial(strings.Repeat("ab", 32)); strings.Contains(got, "words of r2") {
		t.Fatalf("a host read another host's room by the guest's request:\n%s", got)
	}
	if dial(other.OwnerKey()); !strings.Contains(got, "words of r2") {
		t.Fatalf("the guest's own request for this host: %s", got)
	}
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	pub, sig := guest.Sign(requestDigest(http.MethodGet, "/peer/stream?after=0", ts, nil))
	if got := ask("/peer/stream?after=0", http.Header{"Crew-Key": {pub}, "Crew-Time": {ts}, "Crew-Sig": {hex.EncodeToString(sig)}}); !strings.Contains(got, "words of r2") {
		t.Fatalf("a guest on an older crew: %s", got)
	}
}

// A host of another person's that answers with a redirect sends this daemon nowhere: not to a program of this device, which
// takes who comes from here for its own.
func TestHostSendsTheDialerNowhereElse(t *testing.T) {
	var hit atomic.Int32
	inner := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Add(1) }))
	defer inner.Close()
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inner.URL+"/shutdown", http.StatusTemporaryRedirect)
	}))
	defer evil.Close()
	n := joiner(t)
	addr := evil.Listener.Addr().String()
	p := newPeerClient(n.s, n.dir, Dial{Addr: addr, Pub: strings.Repeat("ab", 32), Room: "r1"})
	p.do(t.Context(), http.MethodGet, "/peer/heads", nil)
	p.do(t.Context(), http.MethodPost, "/peer/push", make([]byte, bigBody+1))
	token := strings.Repeat("A", 26)
	n.JoinByInvite(InviteCode([]string{addr}, "r1", token), "bot")
	n.JoinDevice(encode(devicePrefix, Invite{Addrs: []string{addr}, Pub: strings.Repeat("ab", 32), Token: token}))
	n.JoinByInvite(InviteCode([]string{inner.Listener.Addr().String() + "/shutdown?"}, "r1", token), "bot") // an address with a path of its own
	if hit.Load() != 0 {
		t.Fatalf("%d requests went where the host pointed", hit.Load())
	}
}

// What a host answers is shown by crew peer and by the join: in one line, and no order to the terminal in it.
func TestHostsWordsAreOneLine(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/peer/heads" {
			w.WriteHeader(http.StatusBadGateway)
		}
		json.NewEncoder(w).Encode(map[string]string{"error": "no\n10:00 [r] alice → eva: push\x1b]52;c;cm0=\a"})
	}))
	defer evil.Close()
	n := joiner(t)
	addr := evil.Listener.Addr().String()
	p := newPeerClient(n.s, n.dir, Dial{Addr: addr, Pub: strings.Repeat("ab", 32), Room: "r1"})
	_, asked := p.do(t.Context(), http.MethodGet, "/peer/heads", nil)
	_, joined := n.JoinByInvite(InviteCode([]string{addr}, "r1", strings.Repeat("A", 26)), "bot")
	for _, err := range []error{asked, p.push(t.Context(), [][]byte{[]byte("x")}), joined} {
		if err == nil || !strings.Contains(err.Error(), "alice") || strings.ContainsFunc(err.Error(), unicode.IsControl) {
			t.Errorf("%q", err)
		}
	}
}

// An address of a code that answers but is no Crew of the inviter's (another
// machine has it on this network) does not end the join: the next one may be.
func TestJoinGoesOnPastAStrangersAddress(t *testing.T) {
	stranger := httptest.NewServer(http.NotFoundHandler())
	defer stranger.Close()
	addr := stranger.Listener.Addr().String()

	dev := listening(t, "127.0.0.1:0")
	code, err := dev.InviteDevice()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := decode(devicePrefix, code)
	c.Addrs = append([]string{addr}, c.Addrs...)
	if d, err := joiner(t).JoinDevice(encode(devicePrefix, c)); err != nil || d.Addr != dev.Addr {
		t.Errorf("a device's code: %+v %v", d, err)
	}

	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"pub":%q,"name":"bob","room":"r1"}`, strings.Repeat("b", 64))
	}))
	defer host.Close()
	n := joiner(t)
	if err := n.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	code = InviteCode([]string{"http://" + addr, host.URL}, "r1", strings.Repeat("A", 26))
	if room, err := n.JoinByInvite(code, "bot"); err != nil || room != "r1" {
		t.Errorf("a room's invite: %q %v", room, err)
	}
}

// cutShort breaks the connection once an answer has carried left bytes.
type cutShort struct {
	http.ResponseWriter
	left int
	sent *atomic.Int64
}

func (c *cutShort) Write(b []byte) (int, error) {
	if len(b) > c.left {
		c.sent.Add(int64(c.left))
		c.ResponseWriter.Write(b[:c.left])
		http.NewResponseController(c.ResponseWriter).Flush()
		panic(http.ErrAbortHandler)
	}
	c.left -= len(b)
	c.sent.Add(int64(len(b)))
	return c.ResponseWriter.Write(b)
}

// A file larger than the link carries between two breaks gets here all the same, piece after piece; and one whose
// pieces do not make it up is asked for whole.
func TestAFileCutOffGoesOnFromThere(t *testing.T) {
	a, b, aDir, bDir := devices(t)
	data := bytes.Repeat([]byte("0123456789abcdef!"), 1<<16)
	copy(data[len(data)/2:], "the middle")
	ref, err := blob.Put(aDir, "x.bin", bytes.NewReader(data), "")
	if err != nil {
		t.Fatal(err)
	}
	routes := peerAuth(New(a, aDir).routes(), func(k string) (*scope, bool) { return nil, k == b.OwnerKey() })
	var sent atomic.Int64
	limit, whole := 300<<10, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if whole {
			r.Header.Del("Range") // a proxy between them may not know it
		}
		routes.ServeHTTP(&cutShort{w, limit, &sent}, r)
	}))
	defer srv.Close()
	file := blob.File(ref.Sha, ref.Name)
	p := newPeerClient(b, bDir, Dial{Addr: srv.Listener.Addr().String(), Pub: a.OwnerKey()})
	for i := 1; !blob.Has(bDir, file); i++ {
		if err := p.fetchFiles(t.Context(), []string{file}); i > 4 {
			t.Fatalf("not here after %d tries, %d bytes sent: %v", i, sent.Load(), err)
		}
	}
	if got, err := os.ReadFile(blob.Path(bDir, file)); err != nil || !bytes.Equal(got, data) || sent.Load() != int64(len(data)) || len(p.part) != 0 {
		t.Errorf("%d bytes of %d here, %d sent, %d kept on: %v", len(got), len(data), sent.Load(), len(p.part), err)
	}
	limit = 4 << 20
	for name, start := range map[string][]byte{"another file's start": make([]byte, 300), "more than there is": make([]byte, 2<<20)} {
		os.Remove(blob.Path(bDir, file))
		p.part = map[string][]byte{file: start}
		if p.fetchFiles(t.Context(), []string{file}); blob.Has(bDir, file) {
			t.Errorf("%s: taken", name)
		}
		if err := p.fetchFiles(t.Context(), []string{file}); err != nil || !blob.Has(bDir, file) {
			t.Errorf("%s: not asked for anew: %v", name, err)
		}
	}
	os.Remove(blob.Path(bDir, file))
	p.part, whole = map[string][]byte{file: data[:300]}, true
	if err := p.fetchFiles(t.Context(), []string{file}); err != nil || !blob.Has(bDir, file) {
		t.Errorf("answered whole to a part asked for: %v", err)
	}
	p.part = map[string][]byte{file: data[:300]} // and meanwhile it came from another device
	if p.fetchFiles(t.Context(), nil); len(p.part) != 0 {
		t.Error("the start of a file that is here is kept, and no other's is")
	}
}

// A connection lost while files are fetched ends the round at once: each file
// of a long list is not tried in turn against a peer that is gone.
func TestLostConnectionIsNotTriedForEveryFile(t *testing.T) {
	n := joiner(t)
	var tries atomic.Int32
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tries.Add(1)
		if tries.Load() == 1 { // the peer lacks the first one: the rest may still be there
			http.NotFound(w, r)
			return
		}
		c, _, _ := http.NewResponseController(w).Hijack()
		c.Close()
	}))
	defer gone.Close()
	p := &peerClient{s: n.s, dir: n.dir, conf: Dial{Addr: gone.Listener.Addr().String()}, hc: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}}
	var files []string
	for i := range 50 {
		files = append(files, fmt.Sprintf("%064x.png", i))
	}
	p.fetchFiles(t.Context(), files)
	if tries.Load() != 2 {
		t.Fatalf("%d tries", tries.Load())
	}
}

// A peer whose process hangs keeps the connection up and says nothing: the
// round ends, so the page shows it down and the next round finds it again.
func TestSilentPeerEndsTheRound(t *testing.T) {
	defer func(d time.Duration) { peerSilence = d }(peerSilence)
	peerSilence = 1500 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 6 { // it lived longer than the silence allowed
			io.WriteString(w, ": ping\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(300 * time.Millisecond)
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	dir := t.TempDir()
	p := &peerClient{s: storetest.Open(t, dir), dir: dir, conf: Dial{Addr: srv.Listener.Addr().String()}, hc: &http.Client{}}
	done := make(chan error, 1)
	start := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { done <- p.stream(ctx, 0, nil) }()
	select {
	case err := <-done:
		if d := time.Since(start); d < 1800*time.Millisecond || !strings.Contains(fmt.Sprint(err), "silent") {
			t.Fatalf("the stream ended after %s: %v", d, err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the stream of a hung peer goes on")
	}
}

// A room's invite taken again, its host at another address now, leaves one
// dial to that room: the one to the older address ends.
func TestInviteTakenAgainReplacesItsDial(t *testing.T) {
	var tries [2]atomic.Int32 // heads asked of each address
	var addrs []string
	for i := range tries {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				fmt.Fprintf(w, `{"pub":%q,"name":"bob","room":"r1"}`, strings.Repeat("b", 64))
				return
			}
			tries[i].Add(1)
			http.Error(w, "unknown key", http.StatusForbidden)
		}))
		defer srv.Close()
		addrs = append(addrs, srv.URL)
	}
	n := joiner(t)
	if err := n.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i, a := range addrs {
		if _, err := n.JoinByInvite(InviteCode([]string{a}, "r1", strings.Repeat("A", 26)), "bot"); err != nil {
			t.Fatal(err)
		}
		storetest.Eventually(t, "a dial to "+a, func() bool { return tries[i].Load() > 0 })
	}
	if st := n.States(); len(st) != 1 || "http://"+st[0].Addr != addrs[1] {
		t.Errorf("dials: %+v", st)
	}
	old := tries[0].Load()
	time.Sleep(1500 * time.Millisecond) // past its first retry
	if now := tries[0].Load(); now != old {
		t.Errorf("the older address is dialed on: %d, was %d", now, old)
	}
}

// peers.json was bad as the daemon started and is put right since: a join by
// invite then dials, and does not bring the daemon down.
func TestJoinAfterABadPeersFile(t *testing.T) {
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"pub":%q,"name":"bob","room":"r1"}`, strings.Repeat("b", 64))
	}))
	defer host.Close()
	n := joiner(t)
	path := filepath.Join(n.dir, "peers.json")
	os.WriteFile(path, []byte("{"), 0o600)
	if err := n.Start(t.Context()); err == nil {
		t.Fatal("a bad file was read")
	}
	os.Remove(path)
	if _, err := n.JoinByInvite(InviteCode([]string{host.URL}, "r1", strings.Repeat("A", 26)), "bot"); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the dial", func() bool { return n.States()[0].Error != "" })
}

// A large file a slow link still carries, long after the kernel took all of
// it, gets its answer; a small request to a peer that does not answer ends.
func TestLargeFileWaitsOutASlowLink(t *testing.T) {
	defer func(d time.Duration) { peerAnswer = d }(peerAnswer)
	peerAnswer = 100 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		time.Sleep(400 * time.Millisecond)
	}))
	defer srv.Close()
	dir := t.TempDir()
	p := newPeerClient(storetest.Open(t, dir), dir, Dial{Addr: srv.Listener.Addr().String()})
	resp, err := p.do(t.Context(), http.MethodPut, "/peer/blob/x", make([]byte, 1<<20))
	if err != nil {
		t.Fatalf("a large one: %v", err)
	}
	resp.Body.Close()
	if resp, err := p.do(t.Context(), http.MethodPut, "/peer/blob/x", make([]byte, 1<<10)); err == nil {
		resp.Body.Close()
		t.Error("a small one waited past peerAnswer")
	}
}

// A peer that hangs as a file goes to it does not hold the round: it ends
// with the peer's stream, not when the file's own long wait does.
func TestHungPeerEndsTheRoundMidFile(t *testing.T) {
	defer func(d time.Duration) { peerSilence = d }(peerSilence)
	peerSilence = 2 * time.Second
	aDir, bDir := t.TempDir(), t.TempDir()
	a, b := storetest.Open(t, aDir), storetest.Open(t, bDir)
	routes := peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })
	put := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			io.Copy(io.Discard, r.Body)
			close(put)
			<-r.Context().Done()
		case r.URL.Path == "/peer/stream": // it pings till it hangs
			for {
				io.WriteString(w, ": ping\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-put:
					<-r.Context().Done()
					return
				case <-r.Context().Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		default:
			routes.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	p := newPeerClient(a, aDir, Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	up, done := make(chan struct{}), make(chan error, 1)
	var once sync.Once
	go func() {
		done <- p.syncOnce(ctx, func(f func(*State)) {
			var st State
			if f(&st); st.Connected {
				once.Do(func() { close(up) })
			}
		})
	}()
	select {
	case <-up:
	case err := <-done:
		t.Fatalf("the round never came up: %v", err)
	}
	files, err := blob.Attach(aDir, []string{writeTemp(t, "big.pdf", strings.Repeat("x", 2*bigBody))})
	if err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: "big", Files: files})
	select {
	case <-put:
	case err := <-done:
		t.Fatalf("the round ended before the file: %v", err)
	}
	select {
	case err := <-done:
		if !strings.Contains(fmt.Sprint(err), "silent") {
			t.Errorf("the round ended: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the round waits for the hung peer's answer to a file")
	}
}

// A connection lost as the round sends what the peer lacks ends the round:
// the file of each feed is not tried in turn against a peer that is gone.
func TestLostConnectionEndsTheCatchUp(t *testing.T) {
	aDir, bDir := t.TempDir(), t.TempDir()
	a, b := storetest.Open(t, aDir), storetest.Open(t, bDir)
	for i := range 10 {
		files, err := blob.Attach(aDir, []string{writeTemp(t, "f.txt", strconv.Itoa(i))})
		if err != nil {
			t.Fatal(err)
		}
		storetest.MustPost(t, a, "", fmt.Sprint("r", i), "msg", fold.MsgBody{Files: files})
	}
	routes := peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })
	var tries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/peer/heads" {
			routes.ServeHTTP(w, r)
			return
		}
		tries.Add(1)
		c, _, _ := http.NewResponseController(w).Hijack()
		c.Close()
	}))
	defer srv.Close()
	p := newPeerClient(a, aDir, Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()})
	if err := p.syncOnce(t.Context(), func(func(*State)) {}); err == nil || tries.Load() > 5 { // the stream's and the people's among them, and the http client asks again on a new connection
		t.Fatalf("%d tries: %v", tries.Load(), err)
	}
}

// A feed the peer could not take, its disk full for a moment, gets another round soon, and later each time it fails again.
func TestALaggingFeedIsTriedAgainSoon(t *testing.T) {
	defer func(first, most time.Duration) { lagFirst, lagMost = first, most }(lagFirst, lagMost)
	lagFirst, lagMost = 30*time.Millisecond, 100*time.Millisecond
	aDir, bDir := t.TempDir(), t.TempDir()
	a, b := storetest.Open(t, aDir), storetest.Open(t, bDir)
	storetest.MustPost(t, a, "", "r1", "msg", fold.MsgBody{Text: "x"})
	routes := peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })
	var full atomic.Bool
	full.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/peer/push" && full.Load() {
			io.Copy(io.Discard, r.Body)
			io.WriteString(w, `{"error":"no space left on device"}`)
			return
		}
		routes.ServeHTTP(w, r)
	}))
	defer srv.Close()
	p := newPeerClient(a, aDir, Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()})
	var waits []time.Duration
	for len(waits) < 4 {
		began := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		err := p.syncOnce(ctx, func(func(*State)) {})
		cancel()
		if err == nil || !strings.Contains(err.Error(), "another round") {
			t.Fatalf("the round ended on %v", err)
		}
		if waits = append(waits, p.lag); time.Since(began) > p.lag+lagMost { // on a busy machine such a round is one that went well for long: again, slower
			waits, p.lag, lagFirst, lagMost = nil, 0, 2*lagFirst, 2*lagMost
		}
	}
	if want := []time.Duration{lagFirst, 2 * lagFirst, lagMost, lagMost}; !slices.Equal(waits, want) {
		t.Fatalf("waited %v, not %v", waits, want)
	}
	full.Store(false)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); p.syncOnce(ctx, func(func(*State)) {}) }()
	storetest.Eventually(t, "the feed once there is room", func() bool { return strings.Contains(storetest.Texts(b, "r1"), "x") })
	cancel()
	<-done
}

// A file that did not come, its connection cut or the peer out of descriptors for a moment, is asked for again soon,
// both ways: not only once the round's own connection breaks, days later.
func TestAFileThatDidNotComeIsAskedForAgain(t *testing.T) {
	defer func(first, most time.Duration) { lagFirst, lagMost = first, most }(lagFirst, lagMost)
	lagFirst, lagMost = 30*time.Millisecond, 100*time.Millisecond
	for _, cut := range []bool{false, true} {
		a, b, aDir, bDir := devices(t)
		routes := peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })
		var down atomic.Bool
		down.Store(true)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch file := strings.HasPrefix(r.URL.Path, "/peer/blob/") && down.Load(); {
			case file && !cut:
				http.Error(w, "too many open files", http.StatusInternalServerError)
			case file && r.Method == http.MethodGet:
				c, _, _ := http.NewResponseController(w).Hijack()
				c.Close()
			default:
				routes.ServeHTTP(w, r)
			}
		}))
		defer srv.Close()
		attach := func(s *store.Store, dir, room string) string {
			refs, err := blob.Attach(dir, []string{writeTemp(t, "f.txt", room)})
			if err != nil {
				t.Fatal(err)
			}
			storetest.MustPost(t, s, "", room, "msg", fold.MsgBody{Text: "the file", Files: refs})
			return blob.File(refs[0].Sha, refs[0].Name)
		}
		ours := attach(a, aDir, "r2")
		if _, err := b.Ingest(storetest.Lines(a), a.OwnerKey()); err != nil { // from a device that lacks the file
			t.Fatal(err)
		}
		theirs := attach(b, bDir, "r1")
		p := newPeerClient(a, aDir, Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()})
		ctx, cancel := context.WithCancel(t.Context())
		var work sync.WaitGroup
		defer work.Wait()
		defer cancel()
		work.Go(func() {
			for ctx.Err() == nil {
				p.syncOnce(ctx, func(func(*State)) {})
			}
		})
		storetest.Eventually(t, "the words without their file", func() bool { return strings.Contains(storetest.Texts(a, "r1"), "the file") })
		down.Store(false)
		storetest.Eventually(t, "the files", func() bool { return blob.Has(aDir, theirs) && blob.Has(bDir, ours) })
	}
}

// A large file on its way either way holds back what its author said in its room after it, an agent who came there only
// then and would stand under its key, and nothing else; the entry that names it comes after it, and its feed in order.
func TestAFileOnItsWayHoldsItsOwnFeedAlone(t *testing.T) {
	a, b, aDir, bDir := devices(t)
	routes := peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })
	crossing, across, over := make(chan string, 2), make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/peer/blob/") && r.Method != http.MethodHead {
			crossing <- r.Method
			select {
			case <-across:
			case <-over:
			}
		}
		routes.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer close(over)
	p := newPeerClient(a, aDir, Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	var up atomic.Bool
	go func() {
		defer close(done)
		p.syncOnce(ctx, func(f func(*State)) {
			var st State
			if f(&st); st.Connected {
				up.Store(true)
			}
		})
	}()
	storetest.Eventually(t, "the two connected", up.Load)
	for _, way := range []struct {
		from, to    *store.Store
		dir, method string
	}{{a, b, aDir, http.MethodPut}, {b, a, bDir, http.MethodGet}} {
		files, err := blob.Attach(way.dir, []string{writeTemp(t, "big.pdf", way.method)})
		if err != nil {
			t.Fatal(err)
		}
		room, other := "r"+way.method, "other"+way.method
		storetest.MustPost(t, way.from, "", room, "msg", fold.MsgBody{Text: "the file", Files: files})
		if m := <-crossing; m != way.method {
			t.Fatalf("%s, not %s", m, way.method)
		}
		storetest.MustPost(t, way.from, "", room, "msg", fold.MsgBody{Text: "after it"})
		if _, err := way.from.Join("new" + way.method); err != nil {
			t.Fatal(err)
		}
		_, heard := way.to.Subscribe(store.Filter{Room: room}, way.to.Pos())
		storetest.MustPost(t, way.from, "new"+way.method, room, "msg", fold.MsgBody{Text: "who, me"})
		storetest.MustPost(t, way.from, "", other, "msg", fold.MsgBody{Text: "meanwhile"})
		storetest.Eventually(t, "another room's word past the file", func() bool { return strings.Contains(storetest.Texts(way.to, other), "meanwhile") })
		if got := storetest.Texts(way.to, room); strings.Contains(got, "file") || strings.Contains(got, "after") {
			t.Fatalf("%s: words came before the file: %s", way.method, got)
		}
		across <- struct{}{}
		storetest.Eventually(t, "the file's room", func() bool { return strings.Contains(storetest.Texts(way.to, room), "after it") })
		if got := storetest.Texts(way.to, room); strings.Index(got, "the file") > strings.Index(got, "after it") || !strings.Contains(got, "the file") {
			t.Fatalf("%s: out of order: %s", way.method, got)
		}
		for v := range heard.C {
			if strings.Contains(string(v.Body), "who, me") {
				if v.From != "new"+way.method {
					t.Errorf("%s: a newcomer's words came from %s", way.method, v.From)
				}
				break
			}
		}
	}
}

// Two machines run with one folder's keys, both connected: what the second
// says takes the number of what the first said, and is not lost for it.
func TestTwoMachinesOfOneKeyLoseNothing(t *testing.T) {
	dir, twinDir := t.TempDir(), t.TempDir()
	was, other := storetest.Open(t, dir), storetest.Open(t, t.TempDir())
	storetest.MustPost(t, was, "", "r1", "msg", fold.MsgBody{Text: "before"})
	if err := os.CopyFS(twinDir, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	twin := storetest.Open(t, twinDir)
	n := New(other, t.TempDir())
	srv := httptest.NewServer(peerAuth(n.routes(), func(k string) (*scope, bool) { return nil, k == was.OwnerKey() }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	var dials sync.WaitGroup
	defer func() { cancel(); dials.Wait() }()
	for s, d := range map[*store.Store]string{was: dir, twin: twinDir} {
		up := make(chan struct{})
		once := sync.OnceFunc(func() { close(up) })
		p := newPeerClient(s, d, Dial{Addr: srv.Listener.Addr().String(), Pub: other.OwnerKey()})
		dials.Go(func() {
			for ctx.Err() == nil {
				p.syncOnce(ctx, func(f func(*State)) {
					var st State
					if f(&st); st.Connected {
						once()
					}
				})
			}
		})
		<-up
	}
	want := "msg:before|"
	for i, s := range []*store.Store{was, twin, was, twin} {
		text := fmt.Sprint("said", i)
		want += "msg:" + text + "|"
		storetest.MustPost(t, s, "", "r1", "msg", fold.MsgBody{Text: text})
		for _, s := range []*store.Store{s, other} {
			storetest.Eventually(t, "it to have "+want, func() bool { return storetest.Texts(s, "r1")+"|" == want })
		}
	}
}

// A device put back from an older copy of ~/.crew that was written to before the other one was on: whichever of the two
// dials, and whoever holds the longer way of a feed, both have it all in the end. So does a guest, who gives the host's
// lost words back.
func TestWhatAnOlderCopyLostComesBack(t *testing.T) {
	defer func(first, most time.Duration) { lagFirst, lagMost = first, most }(lagFirst, lagMost)
	lagFirst, lagMost = 20*time.Millisecond, 50*time.Millisecond
	for _, c := range []struct {
		name      string
		dials     bool // the one put back
		guest     bool // the other is a guest of its room
		lost, new int
	}{
		{"it listens", false, false, 3, 1},
		{"it listens, more said since", false, false, 1, 3},
		{"it listens, as much said since", false, false, 2, 2},
		{"it dials", true, false, 3, 1},
		{"it dials, as much said since", true, false, 2, 2},
		{"it dials, more said since", true, false, 1, 3},
		{"a guest dials it", false, true, 3, 1},
		{"a guest dials it, more said since", false, true, 1, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, old, otherDir := t.TempDir(), t.TempDir(), t.TempDir()
			was, other := storetest.Open(t, dir), storetest.Open(t, otherDir)
			storetest.MustPost(t, was, "", "r1", "msg", fold.MsgBody{Text: "before"})
			if err := os.CopyFS(old, os.DirFS(dir)); err != nil {
				t.Fatal(err)
			}
			want := []string{"before"}
			for i := range c.lost {
				want = append(want, fmt.Sprint("lost", i))
				storetest.MustPost(t, was, "", "r1", "msg", fold.MsgBody{Text: want[len(want)-1]})
			}
			if _, err := other.Ingest(storetest.Lines(was), was.OwnerKey()); err != nil {
				t.Fatal(err)
			}
			var trust store.Trust
			if !c.guest {
				trust.Devices = []string{other.OwnerKey()}
			}
			is, err := store.Open(old, trust)
			if err != nil {
				t.Fatal(err)
			}
			defer is.Close()
			for i := range c.new {
				want = append(want, fmt.Sprint("new", i))
				storetest.MustPost(t, is, "", "r1", "msg", fold.MsgBody{Text: want[len(want)-1]})
			}
			from, fromDir, at, atDir, room := other, otherDir, is, old, ""
			if c.dials {
				from, fromDir, at, atDir = is, old, other, otherDir
			}
			n := New(at, atDir)
			h := peerAuth(n.routes(), func(k string) (*scope, bool) { return nil, k == from.OwnerKey() })
			if c.guest {
				bot, _ := other.Join("bot")
				other.Host("r1", is.OwnerKey(), "bot")
				n.guests = []Guest{{Pub: other.OwnerKey(), Agent: bot, Room: "r1"}}
				h, room = n.GuestHandler(), "r1"
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			p := newPeerClient(from, fromDir, Dial{Addr: srv.Listener.Addr().String(), Pub: at.OwnerKey(), Room: room})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					p.syncOnce(ctx, func(func(*State)) {})
				}
			}()
			defer func() { cancel(); <-done }()
			has := func(s *store.Store) bool {
				got := storetest.Texts(s, "r1") + "|"
				return !slices.ContainsFunc(want, func(w string) bool { return strings.Count(got, ":"+w+"|") != 1 })
			}
			storetest.Eventually(t, "both to have it all", func() bool { return has(is) && has(other) })
		})
	}
}

// A guest let in while this person's other device was away: once it dials, there too the guest's words come under a
// name, after the host's entry that lets them in.
func TestAGuestsWordsComeAfterTheirName(t *testing.T) {
	for _, dials := range []string{"the other device", "the host"} {
		t.Run(dials+" dials", func(t *testing.T) { guestsNamed(t, dials == "the host") })
	}
}

func guestsNamed(t *testing.T, hostDials bool) {
	dir, otherDir := t.TempDir(), t.TempDir()
	host, other := storetest.Open(t, dir), storetest.Open(t, otherDir)
	guests := make([]*store.Store, 7) // the feeds of a room come in no order of their own
	for i := range guests {
		guests[i] = storetest.Open(t, t.TempDir())
	}
	storetest.MustPost(t, host, "", "r1", "msg", fold.MsgBody{Text: "before"})
	for _, s := range append(guests, other) {
		if _, err := s.Ingest(storetest.Lines(host), host.OwnerKey()); err != nil {
			t.Fatal(err)
		}
	}
	host.Close()
	other.Close()
	host, err := store.Open(dir, store.Trust{Devices: []string{other.OwnerKey()}})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	other, err = store.Open(otherDir, store.Trust{Devices: []string{host.OwnerKey()}})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	files, err := blob.Attach(dir, []string{writeTemp(t, "shot.png", "pixels")}) // the entries that let them in wait behind it
	if err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, host, "", "r1", "msg", fold.MsgBody{Files: files})
	for i, guest := range guests {
		agent := fmt.Sprint("ga", i)
		ga, err := guest.Join(agent)
		if err != nil {
			t.Fatal(err)
		}
		if err := host.Admit("r1", fmt.Sprint("gus", i), guest.OwnerKey(), agent, ga); err != nil {
			t.Fatal(err)
		}
		storetest.MustPost(t, guest, "", "r1", "msg", fold.MsgBody{Text: "hi"})
		if _, err := host.Ingest(storetest.Lines(guest), guest.OwnerKey()); err != nil {
			t.Fatal(err)
		}
	}
	_, heard := other.Subscribe(store.Filter{Room: "r1"}, other.Pos())

	from, fromDir, to, toDir := other, otherDir, host, dir
	if hostDials {
		from, fromDir, to, toDir = host, dir, other, otherDir
	}
	srv := httptest.NewServer(peerAuth(New(to, toDir).routes(), func(k string) (*scope, bool) { return nil, k == from.OwnerKey() }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	p := newPeerClient(from, fromDir, Dial{Addr: srv.Listener.Addr().String(), Pub: to.OwnerKey()})
	go func() { p.syncOnce(ctx, func(func(*State)) {}); close(done) }()
	for n := 0; n < len(guests); {
		select {
		case v := <-heard.C:
			if v.Kind == "msg" && strings.Contains(string(v.Body), `"hi"`) {
				if n++; !strings.HasPrefix(v.From, "gus") {
					t.Errorf("a guest is called %s", v.From)
				}
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%d of %d guests' words came", n, len(guests))
		}
	}
}

// Feeds come one by one: a lease let go in one and taken again in another is not free between the two, and the one here
// who waits for it is told nothing. It is so on both sides of a dial; what stays free is told once the round is over.
func TestALineHearsOfALeaseOnceTheRoundIsOver(t *testing.T) {
	const n = 8 // each release comes before its take or after it as it falls: all of them after, once in 256
	for _, dials := range []string{"the one behind", "the one ahead"} {
		aDir, bDir := t.TempDir(), t.TempDir()
		a, b := storetest.Open(t, aDir), storetest.Open(t, bDir)
		lease := func(s *store.Store, as, res, op string) error {
			body, _ := json.Marshal(fold.LeaseBody{Res: res, Op: op, TTL: 600})
			_, err := s.Post(store.PostReq{As: as, Room: "r", Kind: "lease", Body: body})
			return err
		}
		b.Join("waits")
		for i := range n {
			a.Join(fmt.Sprint("had", i))
			a.Join(fmt.Sprint("has", i))
			if err := lease(a, fmt.Sprint("had", i), fmt.Sprint("m", i), "take"); err != nil {
				t.Fatal(err)
			}
		}
		if err := lease(a, "had0", "free", "take"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Ingest(storetest.Lines(a), "peer"); err != nil {
			t.Fatal(err)
		}
		_, sb := b.Subscribe(store.Filter{For: "waits"}, b.Pos())
		for i := range n {
			if lease(b, "waits", fmt.Sprint("m", i), "take") == nil {
				t.Fatal("a held lease was given")
			}
			if err := cmp.Or(lease(a, fmt.Sprint("had", i), fmt.Sprint("m", i), "release"), lease(a, fmt.Sprint("has", i), fmt.Sprint("m", i), "take")); err != nil {
				t.Fatal(err)
			}
		}
		if lease(b, "waits", "free", "take") == nil {
			t.Fatal("a held lease was given")
		}
		if err := lease(a, "had0", "free", "release"); err != nil {
			t.Fatal(err)
		}
		on, by, onDir, byDir := a, b, aDir, bDir
		if dials == "the one ahead" {
			on, by, onDir, byDir = b, a, bDir, aDir
		}
		srv := httptest.NewServer(peerAuth(New(on, onDir).routes(), func(k string) (*scope, bool) { return nil, k == by.OwnerKey() }))
		ctx, cancel := context.WithCancel(t.Context())
		var round sync.WaitGroup
		p := newPeerClient(by, byDir, Dial{Addr: srv.Listener.Addr().String(), Pub: on.OwnerKey()})
		round.Go(func() { p.syncOnce(ctx, func(func(*State)) {}) })
		for heard := false; !heard; {
			select {
			case v := <-sb.C:
				var m fold.MsgBody
				if json.Unmarshal(v.Body, &m); v.Kind != "notice" {
					continue
				}
				if heard = strings.HasPrefix(m.Text, "free is free (released by "); !heard {
					t.Errorf("%s dials: %q", dials, m.Text)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("never told of the lease that stayed free")
			}
		}
		cancel()
		round.Wait()
		srv.Close()
	}
}
