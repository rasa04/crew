package peer

import (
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
	"sync/atomic"
	"testing"
	"time"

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
	routes := peerAuth(New(b, bDir).routes(), func(k string) (*scope, bool) { return nil, k == a.OwnerKey() })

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
		var st State
		p := &peerClient{s: a, dir: aDir, conf: Dial{Addr: srv.Listener.Addr().String(), Pub: b.OwnerKey()}, hc: &http.Client{}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { p.syncOnce(ctx, func(f func(*State)) { mu.Lock(); f(&st); mu.Unlock() }); close(done) }()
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

// peers.json read and written again comes out as it was: no field renamed,
// dropped or added.
func TestSettingsRoundTrip(t *testing.T) {
	golden.RoundTrip(t, "peers.json", &Config{})
}
