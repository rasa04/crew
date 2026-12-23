package api

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

func TestTwoDevicesSync(t *testing.T) {
	a, b, ca, cb := pair(t)

	// Written on a before b ever heard of the room, and after the link is up.
	if _, err := ca.Write("", "r1", "msg", fold.MsgBody{Text: "from a"}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "a's message on b", func() bool { return strings.Contains(storetest.Texts(b.Store, "r1"), "from a") })
	if _, err := cb.Write("", "r1", "msg", fold.MsgBody{Text: "from b"}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "b's message on a", func() bool { return strings.Contains(storetest.Texts(a.Store, "r1"), "from b") })
	if storetest.Texts(a.Store, "r1") != storetest.Texts(b.Store, "r1") {
		t.Fatalf("rooms differ:\na: %s\nb: %s", storetest.Texts(a.Store, "r1"), storetest.Texts(b.Store, "r1"))
	}

	// An agent on a is woken by a mention written on b.
	var j struct{ Pos uint64 }
	if err := ca.Post("/api/join", map[string]string{"name": "bot"}, &j); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Write("bot", "r1", "msg", fold.MsgBody{Text: "bot here"}); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "bot known on b", func() bool { return b.Store.Pos() > 0 && strings.Contains(storetest.Texts(b.Store, "r1"), "bot here") })
	got, pos := make(chan []store.View, 1), a.Store.Pos() // read before b writes: the ping comes after it
	go func() {
		vs, _ := ca.Wait(t.Context(), store.Filter{For: "bot"}, pos, 5)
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
	case <-time.After(20 * time.Second):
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
	storetest.Eventually(t, "same lease holder on both", func() bool { h := holder(a.Store); return h != "" && h == holder(b.Store) })

	// b keeps the room on disk, not only in memory.
	if _, err := os.Stat(filepath.Join(b.Dir, "rooms", journal.RoomID("r1"))); err != nil {
		t.Fatal(err)
	}
}

// A dialer back with a backlog longer than one batch pushes all of it.
func TestCatchUpPushesEveryBatch(t *testing.T) {
	store.FeedBytes = 4 * journal.MaxBody // a few posts span several batches
	t.Cleanup(func() { store.FeedBytes = store.MaxPeerBody / 2 })
	a, b, _, _ := pair(t)
	a.Close()
	s := storetest.Open(t, a.Dir)
	long := fold.MsgBody{Text: strings.Repeat("x", journal.MaxBody-100), To: []string{"all"}}
	for range store.FeedBytes/journal.MaxBody + 10 {
		storetest.MustPost(t, s, "", "r", "msg", long)
	}
	a, err := Start(a.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	want := fmt.Sprint(s.Heads())
	storetest.Eventually(t, "the whole backlog on b", func() bool { return fmt.Sprint(b.Store.Heads()) == want })
}

// How the page shows people rides the sync between one's devices: a display
// name and a picture set on a show on b after a round, and a later edit on b
// wins back on a. So do rights: each device ends with every version saved.
func TestPeopleGoBetweenDevices(t *testing.T) {
	a, b, _, _ := pair(t)
	round := func() { // a dials b again: a round trades people as it starts
		a.Close()
		var err error
		if a, err = Start(a.Dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
	}
	pic, err := blob.Attach(a.Dir, []string{writeTemp(t, "face.png", "face pixels")})
	if err != nil {
		t.Fatal(err)
	}
	file, name, later := blob.File(pic[0].Sha, pic[0].Name), "Ева", "Евангелина"
	if _, err := fold.SetPerson(a.Dir, "eva", &file, &name, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SaveRights(fold.Rights{Card: map[string][]string{"ai": {"auditor"}}}); err != nil {
		t.Fatal(err)
	}
	round()
	storetest.Eventually(t, "eva's look on b", func() bool {
		p := fold.LoadPeople(b.Dir)["eva"]
		return p.Display == name && p.Avatar == file && blob.Has(b.Dir, file)
	})
	storetest.Eventually(t, "a's rights on b", func() bool { r, _ := fold.LoadRights(b.Dir); return len(r.Card["ai"]) == 1 })
	if _, err := fold.SetPerson(b.Dir, "eva", nil, &later, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.SaveRights(fold.Rights{Card: map[string][]string{"ai": {"auditor", "qa"}}}); err != nil {
		t.Fatal(err)
	}
	round()
	storetest.Eventually(t, "b's later edit on a", func() bool {
		p := fold.LoadPeople(a.Dir)["eva"]
		return p.Display == later && p.Avatar == file
	})
	storetest.Eventually(t, "the same rights on both", func() bool {
		va := fold.RightsVersions(a.Dir)
		r, _ := fold.LoadRights(a.Dir)
		return len(va) == 2 && fmt.Sprint(va) == fmt.Sprint(fold.RightsVersions(b.Dir)) && len(r.Card["ai"]) == 2
	})
}

// A device joins by one code: invite on a, join on b, and once b restarts,
// as crew peer join does, they sync both ways. b counts a's other devices as
// its own; a counts b as its own at once, its peers.json too.
func TestDeviceJoinsByOneCode(t *testing.T) {
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	other := strings.Repeat("c", 64) // a's other device
	start := func(owner string, cfg peer.Config) *Daemon {
		dir, err := os.MkdirTemp("", "vd")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		if err := peer.SaveConfig(dir, cfg); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CREW_OWNER", owner) // another login: only the join makes b's agents a's own
		d, err := Start(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Close)
		return d
	}
	a := start("alice", peer.Config{Listen: "127.0.0.1:0", Allow: []string{other}})
	b := start("rasa", peer.Config{})
	ca, err := client.Dial(a.Dir)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := client.Dial(b.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var inv struct{ Code string }
	if err := ca.Post("/api/peer/invite", nil, &inv); err != nil {
		t.Fatal(err)
	}
	var pd peer.Dial
	if err := cb.Post("/api/peer/join", map[string]string{"code": inv.Code}, &pd); err != nil || pd.Pub != a.Store.OwnerKey() {
		t.Fatalf("join: %+v %v", pd, err)
	}
	cfg, err := peer.LoadConfig(b.Dir)
	if devs := cfg.Trust().Devices; err != nil || len(devs) != 2 || !slices.Contains(devs, a.Store.OwnerKey()) || !slices.Contains(devs, other) {
		t.Fatalf("b's devices: %v %v", devs, err)
	}
	if cfg, _ := peer.LoadConfig(a.Dir); !slices.Contains(cfg.Allow, b.Store.OwnerKey()) {
		t.Fatalf("a's allow: %v", cfg.Allow)
	}
	b.Close()
	if b, err = Start(b.Dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)

	storetest.MustPost(t, a.Store, "", "r1", "msg", fold.MsgBody{Text: "from a"})
	storetest.Eventually(t, "a's message on b", func() bool { return strings.Contains(storetest.Texts(b.Store, "r1"), "from a") })
	if _, err := b.Store.Join("bot"); err != nil {
		t.Fatal(err)
	}
	storetest.MustPost(t, b.Store, "bot", "r1", "msg", fold.MsgBody{Text: "from b's bot"})
	storetest.Eventually(t, "b's bot on a, a's own", func() bool {
		return strings.Contains(storetest.Texts(a.Store, "r1"), "from b's bot") && a.Store.Ours("bot")
	})

	// a's Mac is replaced: another key answers at its address. The dead dial goes, the old key's words stay the person's.
	cfg, err = peer.LoadConfig(b.Dir)
	if err != nil || len(cfg.Dial) != 1 {
		t.Fatalf("b dials %v: %v", cfg.Dial, err)
	}
	lost := strings.Repeat("d", 64)
	cfg.Dial = append(cfg.Dial, peer.Dial{Addr: cfg.Dial[0].Addr, Pub: lost})
	if err := peer.SaveConfig(b.Dir, cfg); err != nil {
		t.Fatal(err)
	}
	if cb, err = client.Dial(b.Dir); err != nil {
		t.Fatal(err)
	}
	if err := ca.Post("/api/peer/invite", nil, &inv); err != nil {
		t.Fatal(err)
	}
	if err := cb.Post("/api/peer/join", map[string]string{"code": inv.Code}, &pd); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = peer.LoadConfig(b.Dir); len(cfg.Dial) != 1 || cfg.Dial[0].Pub != a.Store.OwnerKey() || !slices.Contains(cfg.Trust().Devices, lost) {
		t.Fatalf("b dials %v, its devices %v", cfg.Dial, cfg.Trust().Devices)
	}
}
