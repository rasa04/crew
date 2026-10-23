package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/peer"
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
	if err := peer.SaveConfig(dirs[1], peer.Config{Listen: "127.0.0.1:0", Allow: []string{pubs[0]}}); err != nil {
		t.Fatal(err)
	}
	b, err := startDaemon(dirs[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.close)
	if err := peer.SaveConfig(dirs[0], peer.Config{Dial: []peer.Dial{{Addr: b.peers.Addr, Pub: pubs[1]}}}); err != nil {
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
