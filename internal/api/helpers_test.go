package api

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

// realIter: the hash as the daemon makes it. Under -race one takes a second, so tests that
// do not measure it go with a thousandth of that.
var realIter = hashIter

func iterations(t *testing.T, n int) {
	was := hashIter
	hashIter = n
	t.Cleanup(func() { hashIter = was })
}

// TestMain lets client.Dial start this binary as the daemon, as it starts crew.
// Times print in UTC: the golden files hold them.
func TestMain(m *testing.M) {
	hashIter = realIter / 1000
	time.Local = time.UTC
	cfg := filepath.Join(os.TempDir(), "crew-test-claude") // no Crew plugin of this machine's: one that brings the track the fixtures' cards walk
	os.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if err := storetest.Install(cfg); err != nil {
		panic(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		if err := Serve(platform.Home()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startTest(t *testing.T) (*Daemon, *client.Client) {
	t.Helper()
	return startAs(t, "alice")
}

// startAs starts a daemon of its own person.
func startAs(t *testing.T, owner string) (*Daemon, *client.Client) {
	t.Helper()
	// Short path: unix socket paths are capped at 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "vc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("CREW_OWNER", owner)
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	d, err := Start(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	c, err := client.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d, c
}

// pair starts two daemons; b listens, a dials it.
func pair(t *testing.T) (a, b *Daemon, ca, cb *client.Client) {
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
	if err := peer.SaveConfig(dirs[1], peer.Config{Listen: "127.0.0.1:0", Allow: []string{pubs[0]}}); err != nil {
		t.Fatal(err)
	}
	b, err := Start(dirs[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if err := peer.SaveConfig(dirs[0], peer.Config{Dial: []peer.Dial{{Addr: b.peers.Addr, Pub: pubs[1]}}}); err != nil {
		t.Fatal(err)
	}
	a, err = Start(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	if ca, err = client.Dial(dirs[0]); err != nil {
		t.Fatal(err)
	}
	if cb, err = client.Dial(dirs[1]); err != nil {
		t.Fatal(err)
	}
	return a, b, ca, cb
}

// shareLink shares the room and gives its link, on the address the test listens at.
func shareLink(t *testing.T, d *Daemon, c *client.Client, room string) string {
	t.Helper()
	var out struct{ Urls []string }
	if err := c.Post("/api/share", map[string]any{"room": room}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	return "http://" + d.shareAddr + "/s/" + out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
}

func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func writeTemp(t *testing.T, name, data string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
