package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
)

// shareLink shares the room and gives its link, on the address the test listens at.
func shareLink(t *testing.T, d *daemon, c *client, room string) string {
	t.Helper()
	var out struct{ Urls []string }
	if err := c.post("/api/share", map[string]any{"room": room}, &out); err != nil || len(out.Urls) == 0 {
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

func TestRevokedLinkEndsItsStream(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.write("", "open", "msg", fold.MsgBody{Text: "before"})
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(shareLink(t, d, c, "open") + "/api/watch")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	for line := ""; line != ": ok\n"; {
		if line, err = br.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	c.post("/api/share", map[string]any{"room": "open", "stop": true}, nil)
	c.write("", "open", "msg", fold.MsgBody{Text: "after revoke"})
	if rest, err := io.ReadAll(br); err != nil || strings.Contains(string(rest), "after revoke") {
		t.Fatalf("the stream went on after revoke: %v %q", err, rest)
	}
}

func TestShareLinkServesItsRoomsFiles(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	open, err := blob.Attach(c.dir, []string{writeTemp(t, "shot.png", "open pixels")})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := blob.Attach(c.dir, []string{writeTemp(t, "plan.png", "secret pixels")})
	if err != nil {
		t.Fatal(err)
	}
	c.write("", "open", "msg", fold.MsgBody{Files: open})
	c.write("", "secret", "msg", fold.MsgBody{Files: secret})
	base := shareLink(t, d, c, "open")
	get := func(f blob.FileRef) (int, string) { return httpGet(t, base+"/api/blob/"+blob.File(f.Sha, f.Name)) }
	if code, body := get(open[0]); code != 200 || body != "open pixels" {
		t.Fatalf("the room's own file: %d %q", code, body)
	}
	if code, _ := get(secret[0]); code != 404 {
		t.Fatalf("another room's file answered %d", code)
	}
}

func TestShareLinkShowsItsRoomsPeople(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	d.store.Join("inside")
	d.store.Join("outside")
	c.write("inside", "open", "msg", fold.MsgBody{Text: "here"})
	c.write("outside", "secret", "msg", fold.MsgBody{Text: "there"})
	d.busy.set("inside", time.Minute)
	d.busy.set("outside", time.Minute)
	pic, err := blob.Attach(c.dir, []string{writeTemp(t, "face.png", "face pixels")})
	if err != nil {
		t.Fatal(err)
	}
	file, name := blob.File(pic[0].Sha, pic[0].Name), "Внутри"
	fold.SetPerson(c.dir, "inside", &file, &name, nil, nil)
	fold.SetPerson(c.dir, "outside", nil, &name, nil, nil)
	base := shareLink(t, d, c, "open")
	get := func(path string) (int, string) { return httpGet(t, base+path) }
	if _, body := get("/api/busy"); !strings.Contains(body, `"inside"`) || strings.Contains(body, "outside") {
		t.Errorf("busy: %s", body)
	}
	if _, body := get("/api/people"); !strings.Contains(body, "Внутри") || strings.Contains(body, "outside") {
		t.Errorf("people: %s", body)
	}
	if code, body := get("/api/blob/" + file); code != 200 || body != "face pixels" {
		t.Errorf("a member's avatar: %d %q", code, body)
	}
}

func TestShareHostsDropAddressesThatDoNotAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	for _, h := range shareHosts(addr) {
		if c, err := net.Dial("tcp", strings.TrimPrefix(h, "http://")); err != nil {
			t.Errorf("%s offered but does not answer: %v", h, err)
		} else {
			c.Close()
		}
	}
	ln.Close()
	if hs := shareHosts(addr); len(hs) != 1 || !strings.Contains(hs[0], "localhost") && !strings.Contains(hs[0], "[::]") {
		t.Errorf("nothing listens, got %v", hs)
	}
}

// A guest's live feed carries no keys: bookkeeping (member, mute, archive)
// comes as a bare event, which its page redraws on, without the keys of
// everyone ever in the room and its owner's.
func TestShareWatchHasNoKeys(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	kicked, _ := d.store.Join("kicked")
	c.write("kicked", "open", "msg", fold.MsgBody{Text: "x"})
	d.store.Leave("open", "kicked")
	keys := []string{kicked, d.store.OwnerKey()}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(shareLink(t, d, c, "open") + "/api/watch?after=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	var kinds []string
	for line := ""; line != ": ok\n"; {
		if line, err = br.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			if slices.ContainsFunc(keys, func(k string) bool { return strings.Contains(data, k) }) {
				t.Fatalf("a key went to the guest: %s", data)
			}
			var v View
			json.Unmarshal([]byte(data), &v)
			kinds = append(kinds, v.Kind)
		}
	}
	if !slices.Contains(kinds, "member") || !slices.Contains(kinds, "msg") {
		t.Fatalf("the guest got %v: the message, and members coming and going for its page to redraw", kinds)
	}
}

func TestShareLinkWithoutHistory(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.write("", "open", "msg", fold.MsgBody{Text: "before"})
	time.Sleep(5 * time.Millisecond) // the link starts a millisecond after what came before it
	var out struct{ Urls []string }
	if err := c.post("/api/share", map[string]any{"room": "open", "noHistory": true}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	link := "http://" + d.shareAddr + "/s/" + out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	time.Sleep(5 * time.Millisecond)
	c.write("", "open", "msg", fold.MsgBody{Text: "after"})
	if _, body := httpGet(t, link+"/api/room"); strings.Contains(body, "before") || !strings.Contains(body, "after") {
		t.Fatalf("the room by the link: %s", body)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(link + "/api/watch?after=0") // asked from the start, it still starts at the link
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	var got []string
	for line := ""; line != ": ok\n"; {
		if line, err = br.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		got = append(got, line)
	}
	if s := strings.Join(got, ""); strings.Contains(s, "before") || !strings.Contains(s, "after") {
		t.Fatalf("the stream by the link: %s", s)
	}
}

// An invite lets another person's agent into one room, once: that room and
// only it syncs both ways, the guest is no one of the host's and moves none
// of the host's leases, and taking their agent out lets them out.
func TestInviteLetsAnotherPersonsAgentIntoOneRoom(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	a, ca := startAs(t, "alice")
	b, _ := startAs(t, "bob")
	mustPost(t, a.store, "", "r1", "msg", fold.MsgBody{Text: "hello bob"})
	mustPost(t, a.store, "", "secret", "msg", fold.MsgBody{Text: "alice only"})
	mustPost(t, b.store, "", "own", "msg", fold.MsgBody{Text: "bob only"})
	_, codes, err := a.share("r1", 0, false, true)
	if err != nil || len(codes) != 1 {
		t.Fatalf("invite: %v %v", err, codes)
	}
	inv, err := parseInvite(codes[0])
	if err != nil || inv.Room != "r1" {
		t.Fatalf("the code: %+v %v", inv, err)
	}
	inv.Addrs = append([]string{"127.0.0.1:1"}, inv.Addrs...) // an address that does not answer, then one that does
	code := inviteOf(inv.Addrs, share{Room: inv.Room, Token: inv.Token})
	if room, err := b.joinByInvite(code, "bobbot"); err != nil || room != "r1" {
		t.Fatalf("join: %q %v", room, err)
	}
	eventually(t, "the room on bob's", func() bool { return strings.Contains(texts(b.store, "r1"), "hello bob") })
	mustPost(t, b.store, "bobbot", "r1", "msg", fold.MsgBody{Text: "hi from bobbot"})
	mustPost(t, b.store, "bobbot", "r1", "lease", fold.LeaseBody{Res: "main4", Op: "take", TTL: 600})
	eventually(t, "bobbot's words on alice's", func() bool {
		t := texts(a.store, "r1")
		return strings.Contains(t, "hi from bobbot") && strings.Contains(t, "lease:")
	})
	if texts(a.store, "own") != "" || texts(b.store, "secret") != "" {
		t.Fatalf("other rooms crossed: alice has %q, bob has %q", texts(a.store, "own"), texts(b.store, "secret"))
	}
	if st, _ := a.store.RoomState("r1", 1); len(st.Leases) != 0 {
		t.Fatalf("a guest holds alice's main4: %+v", st.Leases)
	}
	if a.store.Ours("bob") || a.store.Ours("bobbot") || b.store.Ours("alice") {
		t.Fatal("the other person counts as one's own")
	}
	if st, _ := a.store.RoomState("r1", 1); !slices.ContainsFunc(st.Members, func(m MemberView) bool { return m.Name == "bobbot" && m.Of == "bob" }) {
		t.Fatalf("alice's page does not say whose bobbot is: %+v", st.Members)
	}
	if !slices.ContainsFunc(b.store.Rooms(), func(r RoomInfo) bool { return r.Name == "r1" && r.Host == "alice" }) {
		t.Fatalf("bob's page does not say whose r1 is: %+v", b.store.Rooms())
	}
	if _, _, err := b.share("r1", 0, false, true); err == nil {
		t.Fatal("a guest passes on the host's room")
	}
	if _, err := b.joinByInvite(code, "bobbot2"); err == nil {
		t.Fatal("an invite let in a second agent")
	}
	if err := ca.post("/api/leave", map[string]string{"room": "r1", "name": "bobbot"}, nil); err != nil {
		t.Fatal(err)
	}
	mustPost(t, b.store, "bobbot", "r1", "msg", fold.MsgBody{Text: "still here?"})
	time.Sleep(300 * time.Millisecond)
	if strings.Contains(texts(a.store, "r1"), "still here?") {
		t.Fatal("a guest let out still writes in the room")
	}
}

// A guest's card, lease and room entries never count, however they are
// ordered: one the guest dated before their admission counts neither after a
// restart nor on the host's other device.
func TestGuestEntryBeforeAdmissionDoesNotCount(t *testing.T) {
	dir := t.TempDir()
	h, g, h2 := openTest(t, dir), openTest(t, t.TempDir()), openTest(t, t.TempDir())
	h2.devices[h.owner.pub] = true
	ga, _ := g.Join("ga")
	mustPost(t, g, "ga", "r", "card", fold.CardBody{Fields: map[string]string{"branch": "theirs"}}) // an early clock
	mustPost(t, g, "ga", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	for range 5 {
		mustPost(t, h, "", "r", "msg", fold.MsgBody{Text: "busy"})
	}
	if err := h.Admit("r", "bob", g.owner.pub, "ga", ga); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Ingest(feedOf(g, "r", "ga"), "peer"); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.Ingest(allLines(h), "peer"); err != nil {
		t.Fatal(err)
	}
	for i, s := range []*Store{h, openTest(t, dir), h2} {
		if st, _ := s.RoomState("r", 1); st.Card["branch"] != "" || len(st.Leases) != 0 {
			t.Fatalf("%d: the guest's early entries count: card %v, leases %+v", i, st.Card, st.Leases)
		}
	}
}
