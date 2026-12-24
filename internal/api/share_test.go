package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/store/storetest"
)

func TestRevokedLinkEndsItsStream(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.Write("", "open", "msg", fold.MsgBody{Text: "before"})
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
	c.Post("/api/share", map[string]any{"room": "open", "stop": true}, nil)
	c.Write("", "open", "msg", fold.MsgBody{Text: "after revoke"})
	if rest, err := io.ReadAll(br); err != nil || strings.Contains(string(rest), "after revoke") {
		t.Fatalf("the stream went on after revoke: %v %q", err, rest)
	}
}

func TestShareLinkServesItsRoomsFiles(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	open, err := blob.Attach(c.Dir, []string{writeTemp(t, "shot.png", "open pixels")})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := blob.Attach(c.Dir, []string{writeTemp(t, "plan.png", "secret pixels")})
	if err != nil {
		t.Fatal(err)
	}
	c.Write("", "open", "msg", fold.MsgBody{Files: open})
	c.Write("", "secret", "msg", fold.MsgBody{Files: secret})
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
	d.Store.Join("inside")
	d.Store.Join("outside")
	c.Write("inside", "open", "msg", fold.MsgBody{Text: "here"})
	c.Write("outside", "secret", "msg", fold.MsgBody{Text: "there"})
	d.busy.Set("inside", time.Minute)
	d.busy.Set("outside", time.Minute)
	pic, err := blob.Attach(c.Dir, []string{writeTemp(t, "face.png", "face pixels")})
	if err != nil {
		t.Fatal(err)
	}
	file, name, other := blob.File(pic[0].Sha, pic[0].Name), "Внутри", "Снаружи"
	fold.SetPerson(c.Dir, "inside", &file, &name, nil, nil)
	if _, err := fold.SetPerson(c.Dir, "outside", nil, &other, nil, nil); err != nil {
		t.Fatal(err)
	}
	base := shareLink(t, d, c, "open")
	get := func(path string) (int, string) { return httpGet(t, base+path) }
	if _, body := get("/api/busy"); !strings.Contains(body, `"inside"`) || strings.Contains(body, "outside") {
		t.Errorf("busy: %s", body)
	}
	if _, body := get("/api/people"); !strings.Contains(body, "Внутри") || strings.Contains(body, "outside") {
		t.Errorf("people: %s", body)
	}
	// Its page and the human's hear of a name given since from what they poll, the link's of its own people alone.
	rev := func() (page, link string) {
		var own struct{ People json.Number }
		c.Get("/api/busy", &own)
		_, body := get("/api/busy")
		return own.People.String(), body
	}
	page, link := rev()
	name = "Иначе"
	fold.SetPerson(c.Dir, "outside", nil, &name, nil, nil)
	if p, l := rev(); p == page || l != link {
		t.Errorf("another room's person renamed: the page's %s then %s, the link's %s then %s", page, p, link, l)
	}
	name = "Свой"
	fold.SetPerson(c.Dir, "inside", nil, &name, nil, nil)
	if _, l := rev(); l == link {
		t.Error("the link's page is not told of its member's new name")
	}
	if code, body := get("/api/blob/" + file); code != 200 || body != "face pixels" {
		t.Errorf("a member's avatar: %d %q", code, body)
	}
}

// The page asks for the links while the first of them opens the listener: under -race.
func TestLinksAreListedWhileTheFirstOpens(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.Write("", "open", "msg", fold.MsgBody{Text: "hi"})
	var wg sync.WaitGroup
	wg.Go(func() {
		for len(d.liveShares(true)) == 0 {
		}
	})
	if _, _, err := d.share("open", 0, false, false, false); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
}

// A link the port did not let open is not left live: it would start working at the daemon's next start.
func TestLinkThatDidNotOpenIsNoLink(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv("CREW_SHARE_ADDR", ln.Addr().String())
	d, c := startTest(t)
	c.Write("", "open", "msg", fold.MsgBody{Text: "hi"})
	if err := c.Post("/api/share", map[string]any{"room": "open"}, nil); err == nil {
		t.Fatal("a link with its port taken")
	}
	if ls := d.liveShares(false); len(ls) != 0 {
		t.Fatalf("left behind: %+v", ls)
	}
}

// A links file that does not read takes the links with it, not the guests' way in: their rooms still sync.
func TestGuestsSyncPastABrokenLinksFile(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, _ := startTest(t)
	if err := d.peers.AddGuest(peer.Guest{Name: "bob", Room: "r1"}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(sharesPath(d.Dir), []byte(`[{"room":`), 0o600)
	if err := d.loadShares(); err != nil || d.shareAddr == "" {
		t.Fatalf("guests have nowhere to sync: %v", err)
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
	kicked, _ := d.Store.Join("kicked")
	c.Write("kicked", "open", "msg", fold.MsgBody{Text: "x"})
	d.Store.Leave("open", "kicked")
	keys := []string{kicked, d.Store.OwnerKey()}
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
			var v store.View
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
	pinned, _ := c.Write("", "open", "msg", fold.MsgBody{Text: "before"})
	c.Write("", "open", "pin", fold.PinBody{Entry: pinned.ID, On: true})
	for title, state := range map[string]string{"done before": "completed", "still going": "working"} {
		if _, err := c.Write("", "open", "task", fold.TaskBody{State: state, Text: title}); err != nil {
			t.Fatal(err)
		}
	}
	d.Store.Join("asker")
	ask, _ := c.Write("asker", "open", "ask", fold.AskBody{Text: "asked before?"})
	if _, err := c.Write("asker", "open", "ask", fold.AskBody{Text: "open since before?"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // the link starts a millisecond after what came before it
	var out struct{ Urls []string }
	if err := c.Post("/api/share", map[string]any{"room": "open", "noHistory": true}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	link := "http://" + d.shareAddr + "/s/" + out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	time.Sleep(5 * time.Millisecond)
	c.Write("", "open", "msg", fold.MsgBody{Text: "after"})
	c.Write("", "open", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"}) // the owner reads an answer with its question
	if _, body := httpGet(t, link+"/api/thread?id="+ask.ID); strings.Contains(body, "before") || !strings.Contains(body, "yes") {
		t.Fatalf("the question's thread by the link: %s", body)
	}
	if _, body := httpGet(t, link+"/api/room"); strings.Contains(body, "before") || !strings.Contains(body, "after") || !strings.Contains(body, "still going") {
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
	storetest.MustPost(t, a.Store, "", "r1", "msg", fold.MsgBody{Text: "hello bob"})
	a.Store.Join("abot")
	storetest.MustPost(t, a.Store, "abot", "r1", "msg", fold.MsgBody{Text: "and I am hers"})
	storetest.MustPost(t, a.Store, "", "secret", "msg", fold.MsgBody{Text: "alice only"})
	storetest.MustPost(t, b.Store, "", "own", "msg", fold.MsgBody{Text: "bob only"})
	alices, bobs := "Алиса", "Боб"
	fold.SetPerson(a.Dir, "alice", nil, &alices, nil, nil)
	fold.SetPerson(b.Dir, "bob", nil, &bobs, nil, nil)
	a.Store.SaveRights(fold.Rights{Card: map[string][]string{"ai": {"auditor"}}})
	b.Store.SaveRights(fold.Rights{Card: map[string][]string{"e2e": {"tester"}}})
	_, codes, err := a.share("r1", 0, false, true, false)
	if err != nil || len(codes) != 1 {
		t.Fatalf("invite: %v %v", err, codes)
	}
	inv, err := peer.ParseInvite(codes[0])
	if err != nil || inv.Room != "r1" {
		t.Fatalf("the code: %+v %v", inv, err)
	}
	inv.Addrs = append([]string{"127.0.0.1:1"}, inv.Addrs...) // an address that does not answer, then one that does
	code := peer.InviteCode(inv.Addrs, inv.Room, inv.Token)
	if room, err := b.peers.JoinByInvite(code, "bobbot"); err != nil || room != "r1" {
		t.Fatalf("join: %q %v", room, err)
	}
	storetest.Eventually(t, "the room on bob's", func() bool { return strings.Contains(storetest.Texts(b.Store, "r1"), "hello bob") })
	if !bytes.Contains(bytes.Join(storetest.Lines(b.Store), nil), []byte(`"host":"`+a.Store.OwnerKey())) {
		t.Error("bob's other devices are not told whose the room is")
	}
	storetest.MustPost(t, b.Store, "bobbot", "r1", "msg", fold.MsgBody{Text: "hi from bobbot"})
	storetest.Eventually(t, "bobbot's words on alice's", func() bool { return strings.Contains(storetest.Texts(a.Store, "r1"), "hi from bobbot") })
	// What would reach no one is refused as it is written: alice's card and leases, and an agent of bob's she let in not.
	b.Store.Join("second")
	for as, body := range map[string]any{"bobbot": fold.LeaseBody{Res: "main4", Op: "take", TTL: 600}, "": fold.CardBody{Fields: map[string]string{"branch": "bob's"}}, "second": fold.MsgBody{Text: "me too"}} {
		kind := map[string]string{"bobbot": "lease", "": "card", "second": "msg"}[as]
		if _, err := storetest.TryPost(b.Store, as, "r1", kind, body); err == nil || !strings.Contains(err.Error(), "alice's room") {
			t.Errorf("%s of %q in alice's room: %v", kind, as, err)
		}
	}
	storetest.MustPost(t, b.Store, "", "r1", "card", fold.CardBody{Fields: map[string]string{"folder": "bob's"}}) // where it lies in his list
	if err := b.Store.Enter("second", []string{"r1"}); err == nil {
		t.Error("an agent alice did not let in entered her room")
	}
	if err := b.Store.Leave("r1", "abot"); err == nil || !strings.Contains(err.Error(), "alice's room") {
		t.Errorf("a guest took the host's agent out, for his own eyes alone: %v", err)
	}
	if storetest.Texts(a.Store, "own") != "" || storetest.Texts(b.Store, "secret") != "" {
		t.Fatalf("other rooms crossed: alice has %q, bob has %q", storetest.Texts(a.Store, "own"), storetest.Texts(b.Store, "secret"))
	}
	if st, _ := a.Store.RoomState("r1", 1); len(st.Leases) != 0 {
		t.Fatalf("a guest holds alice's main4: %+v", st.Leases)
	}
	// Sent back what she wrote while the two caught up, alice refuses it, and bob's page says for five minutes that she lags.
	for _, k := range []string{a.Store.OwnerKey(), a.Store.PubOf("abot")} {
		if id := journal.RoomID("r1"); b.Store.LetIn(id, k) || !b.Store.LetIn(id, b.Store.OwnerKey()) {
			t.Errorf("bob sends alice's words back to her: %s", journal.Short(k))
		}
	}
	if a.Store.Ours("bob") || a.Store.Ours("bobbot") || b.Store.Ours("alice") {
		t.Fatal("the other person counts as one's own")
	}
	if _, ok := fold.LoadPeople(b.Dir)["alice"]; ok || fold.LoadPeople(a.Dir)["bob"].Display != "" {
		t.Fatal("people.json crossed to the other person's Crew")
	}
	if len(fold.RightsVersions(a.Dir)) != 1 || len(fold.RightsVersions(b.Dir)) != 1 {
		t.Fatal("rights crossed to the other person's Crew")
	}
	if st, _ := a.Store.RoomState("r1", 1); !slices.ContainsFunc(st.Members, func(m store.MemberView) bool { return m.Name == "bobbot" && m.Of == "bob" }) {
		t.Fatalf("alice's page does not say whose bobbot is: %+v", st.Members)
	}
	if !slices.ContainsFunc(b.Store.Rooms(), func(r store.RoomInfo) bool { return r.Name == "r1" && r.Host == "alice" }) {
		t.Fatalf("bob's page does not say whose r1 is: %+v", b.Store.Rooms())
	}
	if _, _, err := b.share("r1", 0, false, true, false); err == nil {
		t.Fatal("a guest passes on the host's room")
	}
	storetest.MustPost(t, a.Store, "", "r1", "card", fold.CardBody{Fields: map[string]string{"topic": "Shared work"}})
	storetest.Eventually(t, "the room's title on bob's", func() bool { return b.Store.Card("r1", "topic") != "" })
	// Her card names a room of hers after his pipeline: what Crew finds broken on his Mac stays in a room of his.
	b.Store.Join("orchestrator")
	storetest.MustPost(t, b.Store, "", "ops", "card", fold.CardBody{Fields: map[string]string{"responsible": "orchestrator"}})
	storetest.MustPost(t, a.Store, "", "r1", "card", fold.CardBody{Fields: map[string]string{"responsible": "orchestrator", "pipeline": "yes"}})
	storetest.Eventually(t, "her card on bob's", func() bool { return b.Store.Card("r1", "pipeline") != "" })
	tellOrchestrator(b.Store, "peers.json is broken")
	if strings.Contains(storetest.Texts(b.Store, "r1"), "peers.json") || !strings.Contains(storetest.Texts(b.Store, "ops"), "peers.json") {
		t.Fatal("what Crew tells bob's orchestrator went to alice's room")
	}
	if _, _, err := b.share("Shared work", 0, false, false, false); err == nil {
		t.Fatal("a guest passes on the host's room, called by its title")
	}
	if _, err := b.peers.JoinByInvite(code, "bobbot2"); err == nil {
		t.Fatal("an invite let in a second agent")
	}
	if err := ca.Post("/api/leave", map[string]string{"room": "r1", "name": "bobbot"}, nil); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the guests hear they are out", func() bool {
		id := journal.RoomID("r1")
		return !b.Store.LetIn(id, b.Store.OwnerKey()) && !b.Store.LetIn(id, b.Store.PubOf("bobbot"))
	})
	for _, as := range []string{"bobbot", ""} { // the last they heard of the room is that they are out of it
		if _, err := storetest.TryPost(b.Store, as, "r1", "msg", fold.MsgBody{Text: "still here?"}); err == nil || !strings.Contains(err.Error(), "not let in") {
			t.Errorf("%q writes in a room they were let out of: %v", as, err)
		}
	}
	if strings.Contains(storetest.Texts(a.Store, "r1"), "still here?") {
		t.Fatal("a guest let out still writes in the room")
	}
	if st, _ := a.Store.RoomState("r1", 1); slices.ContainsFunc(st.Members, func(m store.MemberView) bool { return m.Name == "bob" }) {
		t.Fatalf("bob stands in the room his agent was taken out of: %+v", st.Members)
	}
	// One out whose way in stayed, peers.json not written: taken out again, they are let out.
	if err := a.peers.AddGuest(peer.Guest{Pub: b.Store.OwnerKey(), Name: "bob", Agent: b.Store.PubOf("bobbot"), AgentName: "bobbot", Room: "r1"}); err != nil {
		t.Fatal(err)
	}
	if ca.Post("/api/leave", map[string]string{"room": "r1", "name": "bobbot"}, nil); a.peers.HasGuests() {
		t.Fatal("a guest out of the room could not be let out")
	}
}

// A link's tabs in sight count, picked ones only: a tab left or hidden is not someone looking.
func TestShareLinkCountsTabsInSight(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.Write("", "open", "msg", fold.MsgBody{Text: "hi"})
	base := shareLink(t, d, c, "open")
	seen := func(tab string, visible bool) {
		r, err := http.Post(base+"/api/seen", "application/json", strings.NewReader(fmt.Sprintf(`{"tab":%q,"visible":%v}`, tab, visible)))
		if err != nil || r.StatusCode != http.StatusNoContent {
			t.Fatalf("seen %s: %v %v", tab, err, r)
		}
		r.Body.Close()
	}
	seeing := func() int {
		for _, sh := range d.liveShares(false) {
			if sh.Room == "open" && !sh.Invite {
				return sh.Seeing
			}
		}
		return -1
	}
	seen("a", true)
	seen("b", true)
	seen("c", false)
	if n := seeing(); n != 2 {
		t.Fatalf("two tabs in sight, counted %d", n)
	}
	seen("a", false)
	if n := seeing(); n != 1 {
		t.Fatalf("a tab left, counted %d", n)
	}
	d.stopShares("open", false)
	if d.viewers[strings.TrimPrefix(base[strings.LastIndex(base, "/s/"):], "/s/")] != nil {
		t.Error("a revoked link kept its tabs")
	}
}

// A folder link lets in the rooms of the folder its room heads, at any depth, as they come; a room outside stays
// out, and a room link reads its own room alone.
func TestFolderLinkReadsItsFolder(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.Write("", "research", "msg", fold.MsgBody{Text: "head"})
	c.Write("", "EPIC-1", "card", fold.CardBody{Fields: map[string]string{"folder": "research"}})
	c.Write("", "SUB-1", "card", fold.CardBody{Fields: map[string]string{"folder": "EPIC-1"}})
	c.Write("", "secret", "msg", fold.MsgBody{Text: "outside"})
	var out struct{ Urls []string }
	if err := c.Post("/api/share", map[string]any{"room": "research", "tree": true}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	tree := "http://" + d.shareAddr + "/s/" + out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	c.Write("", "notes", "card", fold.CardBody{Fields: map[string]string{"folder": "research/old"}}) // come after the link
	// Another person's room, here by her invite: links to it are hers to give.
	guest := storetest.Open(t, t.TempDir())
	d.Store.Join("helper")
	d.Store.Host("carols", guest.OwnerKey(), "helper")
	c.Write("", "carols", "card", fold.CardBody{Fields: map[string]string{"folder": "research"}})
	for room, want := range map[string]int{"SUB-1": 200, "notes": 200, "research": 200, "secret": 404, "carols": 404} {
		if code, _ := httpGet(t, tree+"/api/room?name="+room); code != want {
			t.Errorf("folder link, %s: %d, want %d", room, code, want)
		}
	}
	d.Store.Join("bot")
	storetest.MustPost(t, d.Store, "bot", "SUB-1", "msg", fold.MsgBody{Text: "yours", To: []string{"alice"}})
	storetest.MustPost(t, d.Store, "", "notes", "mute", fold.MuteBody{On: true})
	_, list := httpGet(t, tree+"/api/rooms")
	if strings.Contains(list, `"for_me"`) || strings.Contains(list, `"muted"`) { // the owner's marks, not the guest's
		t.Errorf("a guest's list has what waits on the owner and what they muted: %s", list)
	}
	if !strings.Contains(list, `"SUB-1"`) || strings.Contains(list, `"secret"`) || strings.Contains(list, `"carols"`) {
		t.Errorf("folder link's rooms: %s", list)
	}
	if ls := d.liveShares(true); len(ls) != 1 || !ls[0].Tree { // the page says of a link that its folder goes with it
		t.Errorf("the links as the page lists them: %+v", ls)
	}
	// The reader scrolls up past a thousand entries: the page asks for 300 more each time.
	for i := range 310 {
		storetest.MustPost(t, d.Store, "", "notes", "msg", fold.MsgBody{Text: "line " + strconv.Itoa(i)})
	}
	if _, body := httpGet(t, tree+"/api/room?name=notes&limit=1200"); !strings.Contains(body, `"line 0"`) {
		t.Error("asked for 1200 entries back, a folder link gave the newest 300")
	}
	one := shareLink(t, d, c, "research")
	if _, body := httpGet(t, one+"/api/room?name=SUB-1"); !strings.Contains(body, `"name":"research"`) || strings.Contains(body, "EPIC-1") {
		t.Errorf("a room link read another room, or names one: %s", body)
	}
	// A link to a folder within a folder names the rooms in its own, not the ones over it.
	c.Post("/api/share", map[string]any{"room": "EPIC-1", "tree": true}, &out)
	epic := "http://" + d.shareAddr + "/s/" + out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	for room, want := range map[string]store.RoomState{"EPIC-1": {Under: []string{"SUB-1"}}, "SUB-1": {Up: "EPIC-1", Path: []string{"EPIC-1"}}} {
		_, body := httpGet(t, epic+"/api/room?name="+room)
		var st store.RoomState
		json.Unmarshal([]byte(body), &st)
		if _, over := st.Topics["research"]; over || st.Up != want.Up || !slices.Equal(st.Path, want.Path) || !slices.Equal(st.Under, want.Under) {
			t.Errorf("%s by its folder's link: up %q, path %v, under %v, topics %v", room, st.Up, st.Path, st.Under, st.Topics)
		}
	}
}

// A share link's page draws its room's track: it gets the steps, and nothing of the device the plugin sits on.
func TestShareLinkGetsTheTrack(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.Write("", "T-1", "card", fold.CardBody{Fields: map[string]string{"work": "run"}})
	code, body := httpGet(t, shareLink(t, d, c, "T-1")+"/api/flow")
	var f flow.Flow
	if err := json.Unmarshal([]byte(body), &f); code != 200 || err != nil || len(f.Track) != len(storetest.Track) || f.Track[1].Step != "work" {
		t.Fatalf("the link's flow: %d %v %s", code, err, body)
	}
	if strings.Contains(body, os.TempDir()) || strings.Contains(body, "null") {
		t.Fatalf("the link's flow names a path of this device, or holds a null: %s", body)
	}
	if code, _ := httpGet(t, "http://"+d.shareAddr+"/s/no-such-link/api/flow"); code == 200 {
		t.Fatal("a link nobody made reads the flow")
	}
}

// A thread opens by the link too, from where the link starts: the page asks for it when a reply's count is clicked.
func TestShareLinkOpensAThread(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	root, err := c.Write("", "open", "msg", fold.MsgBody{Text: "root"})
	if err != nil {
		t.Fatal(err)
	}
	c.Write("", "open", "msg", fold.MsgBody{Text: "reply", Thread: root.ID})
	link := shareLink(t, d, c, "open")
	if code, body := httpGet(t, link+"/api/thread?id="+root.ID); code != 200 || !strings.Contains(body, "root") || !strings.Contains(body, "reply") {
		t.Fatalf("the thread by the link: %d %s", code, body)
	}
	c.Write("", "other", "msg", fold.MsgBody{Text: "elsewhere"})
	if code, body := httpGet(t, link+"/api/thread?name=other&id="+root.ID); strings.Contains(body, "elsewhere") {
		t.Fatalf("a room link read another room's thread: %d %s", code, body)
	}
}

// A room named by its title is the same room to a link and to a guest: the link is kept by the room's name, so the page
// lists and stops it, its folder comes with it and a new title does not break it; a guest taken out so is let out.
func TestLinksAndGuestsGoByTheRoomsName(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	b, _ := startAs(t, "bob")
	c.Write("", "ID-1", "card", fold.CardBody{Fields: map[string]string{"topic": "Заголовок"}})
	c.Write("", "SUB-1", "card", fold.CardBody{Fields: map[string]string{"folder": "ID-1"}})
	var out struct {
		Urls    []string
		Code    string
		Stopped int
	}
	if err := c.Post("/api/share", map[string]any{"room": "Заголовок", "tree": true}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	link := "http://" + d.shareAddr + "/s/" + out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	c.Write("", "ID-1", "card", fold.CardBody{Fields: map[string]string{"topic": "Другой"}})
	if _, body := httpGet(t, link+"/api/rooms"); !strings.Contains(body, `"SUB-1"`) {
		t.Errorf("the folder by a link made by its title: %s", body)
	}
	if err := c.Post("/api/share", map[string]any{"room": "Другой", "stop": true}, &out); err != nil || out.Stopped != 1 {
		t.Errorf("stopped %d links: %v", out.Stopped, err)
	}
	if err := c.Post("/api/share", map[string]any{"room": "Другой", "invite": true}, &out); err != nil {
		t.Fatal(err)
	}
	if room, err := b.peers.JoinByInvite(out.Code, "bobbot"); err != nil || room != "ID-1" {
		t.Fatalf("an invite by the title: %q %v", room, err)
	}
	if err := c.Post("/api/leave", map[string]string{"room": "Другой", "name": "bobbot"}, nil); err != nil || d.peers.HasGuests() {
		t.Fatalf("a guest taken out of the room by its title still syncs it: %v", err)
	}
}

// A host's orchestrator in the room leaves the guest's Crew its own: a session joins under that name alone, so a Crew
// installed for the invite could start none.
func TestGuestsCrewHasItsOwnOrchestrator(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	a, _ := startAs(t, "alice")
	b, cb := startAs(t, "bob")
	a.Store.Join("orchestrator")
	storetest.MustPost(t, a.Store, "orchestrator", "r1", "msg", fold.MsgBody{Text: "alice's"})
	_, codes, err := a.share("r1", 0, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.peers.JoinByInvite(codes[0], "bobbot"); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "alice's orchestrator on bob's", func() bool { return b.Store.Known("orchestrator") })
	if err := cb.Post("/api/join", map[string]any{"name": "orchestrator", "session": os.Getpid()}, nil); err != nil {
		t.Fatalf("bob's own orchestrator: %v", err)
	}
	if !b.Store.LocalAgent("orchestrator") || b.Store.PubOf("orchestrator") == a.Store.PubOf("orchestrator") {
		t.Fatal("bob's orchestrator is alice's")
	}
	if storetest.MustPost(t, b.Store, "orchestrator", "own", "msg", fold.MsgBody{Text: "bob's"}); !b.Store.Ours("orchestrator") {
		t.Fatal("bob's orchestrator is not bob's")
	}
}

// A room of the guest's own named as the invite's is not the inviter's to have: joined, it would send them its history.
func TestInviteDoesNotTakeTheGuestsOwnRoom(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	a, _ := startAs(t, "alice")
	b, _ := startAs(t, "bob")
	c, _ := startAs(t, "carol")
	invite := func(d *Daemon) string {
		_, codes, err := d.share("T-1", 0, false, true, false)
		if err != nil {
			t.Fatal(err)
		}
		return codes[0]
	}
	storetest.MustPost(t, a.Store, "", "T-1", "msg", fold.MsgBody{Text: "alice's"})
	storetest.MustPost(t, b.Store, "", "T-1", "msg", fold.MsgBody{Text: "bob's own"})
	storetest.MustPost(t, c.Store, "", "T-1", "msg", fold.MsgBody{Text: "carol's"})
	code := invite(a)
	if _, err := b.peers.JoinByInvite(code, "bobbot"); err == nil || b.Store.Hosted("T-1") || len(b.Store.LocalAgents()) != 0 {
		t.Fatalf("bob's own room went to alice: %v, agents %v", err, b.Store.LocalAgents())
	}
	d, _ := startAs(t, "dave")
	if _, err := d.peers.JoinByInvite(code, "davebot"); err != nil { // the refusal left the invite good
		t.Fatal(err)
	}
	storetest.Eventually(t, "alice's room", func() bool { return strings.Contains(storetest.Texts(d.Store, "T-1"), "alice's") })
	if _, err := d.peers.JoinByInvite(invite(a), "davebot2"); err != nil { // a second agent of a guest's, by the same host
		t.Fatal(err)
	}
	if _, err := d.peers.JoinByInvite(invite(c), "davebot"); err == nil {
		t.Fatal("alice's room at dave's became carol's")
	}
	time.Sleep(200 * time.Millisecond)
	if s := storetest.Texts(c.Store, "T-1"); strings.Contains(s, "alice's") {
		t.Fatalf("carol reads alice's room: %s", s)
	}
}

// The guest's orchestrator puts the host's room away for him: how it stands in his list is his own, so his Crew does
// not send it to be refused, which broke the sync off and had it lag ever after.
func TestGuestPutsTheHostsRoomAway(t *testing.T) {
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	a, _ := startAs(t, "alice")
	b, _ := startAs(t, "bob")
	storetest.MustPost(t, a.Store, "", "r1", "msg", fold.MsgBody{Text: "hello bob"})
	_, codes, err := a.share("r1", 0, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.peers.JoinByInvite(codes[0], "bobbot"); err != nil {
		t.Fatal(err)
	}
	storetest.Eventually(t, "the room on bob's", func() bool { return strings.Contains(storetest.Texts(b.Store, "r1"), "hello bob") })
	storetest.Eventually(t, "the sync", func() bool { return b.peers.States()[0].Connected })
	b.Store.Join("orchestrator")
	storetest.MustPost(t, b.Store, "orchestrator", "r1", "archive", fold.MuteBody{On: true})
	storetest.MustPost(t, b.Store, "bobbot", "r1", "msg", fold.MsgBody{Text: "done here"})
	storetest.Eventually(t, "bobbot's words", func() bool { return strings.Contains(storetest.Texts(a.Store, "r1"), "done here") })
	if st := b.peers.States()[0]; !st.Connected || st.Error != "" {
		t.Fatalf("bob's sync: %+v", st)
	}
}
