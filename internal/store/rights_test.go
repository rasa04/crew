package store

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
)

// Rights hold the writes of agents: card fields and leases.
func TestRights(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for _, n := range []string{"settings-1", "auditor", "tester-2", "builder"} {
		s.Join(n)
	}
	if _, err := fold.SaveRights(dir, fold.Rights{Card: map[string][]string{"ai": {"auditor"}, "e2e": {"tester*"}}, Lease: map[string][]string{"main4": {"builder"}}}); err != nil {
		t.Fatal(err)
	}
	mustPost(t, s, "", "T-1", "msg", fold.MsgBody{Text: "the room"}) // an agent writes the card of a room there is
	mustPost(t, s, "", "builds", "msg", fold.MsgBody{Text: "the room"})
	if _, err := tryPost(s, "settings-1", "T-404", "card", fold.CardBody{Fields: map[string]string{"build": "run main4"}}); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("an agent's card opened a room: %v", err)
	}
	card := func(as, k string) error {
		_, err := tryPost(s, as, "T-1", "card", fold.CardBody{Fields: map[string]string{k: "ok"}})
		return err
	}
	if err := card("settings-1", "ai"); err == nil || !strings.Contains(err.Error(), "@auditor") {
		t.Errorf("a task agent set its AI audit: %v", err)
	}
	if _, err := tryPost(s, "settings-1", "T-1", "card", fold.CardBody{Fields: map[string]string{"ai": ""}}); err != nil {
		t.Errorf("a task agent could not take its AI audit back after a push: %v", err)
	}
	if err := card("settings-1", "step"); err == nil || !strings.Contains(err.Error(), "only the human or the orchestrator") {
		t.Errorf("a task agent put its room in the pipeline: %v", err)
	}
	s.Join("orchestrator")
	if err := card("orchestrator", "step"); err != nil {
		t.Errorf("the orchestrator could not put a room in the pipeline: %v", err)
	}
	for _, c := range [][2]string{{"auditor", "ai"}, {"tester-2", "e2e"}, {"settings-1", "branch"}, {"", "ai"}, {"", "step"}} {
		if err := card(c[0], c[1]); err != nil {
			t.Errorf("%s setting %s: %v", c[0], c[1], err)
		}
	}
	if _, err := tryPost(s, "settings-1", "builds", "lease", fold.LeaseBody{Op: "take", Res: "main4"}); err == nil {
		t.Error("a task agent took main4")
	}
	if _, err := tryPost(s, "builder", "builds", "lease", fold.LeaseBody{Op: "take", Res: "main4"}); err != nil {
		t.Errorf("the builder could not take main4: %v", err)
	}
	role := "tester"
	fold.SetPerson(dir, "eva", nil, nil, nil, &role)
	s.Join("eva")
	fold.SaveRights(dir, fold.Rights{Card: map[string][]string{"e2e": {"tester"}}})
	if err := card("eva", "e2e"); err != nil {
		t.Errorf("a tester by role: %v", err)
	}
	if err := card("settings-1", "e2e"); err == nil {
		t.Error("an agent of another role set e2e")
	}
	if _, err := tryPost(s, "settings-1", "e2e", "lease", fold.LeaseBody{Op: "take", Res: "e2e-user"}); err != nil {
		t.Errorf("a resource no rule names: %v", err)
	}
}

// A tester's results stay in the cards once it is taken off the team, as the nightly sweep does with one three days
// idle, or put on another role: judged by the role it has now, they went at the next restart.
func TestAFormerRolesWritesStay(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	role := func(name, r string) {
		t.Helper()
		if _, err := fold.SetPerson(dir, name, nil, nil, nil, &r); err != nil {
			t.Fatal(err)
		}
	}
	mustPost(t, s, "", "T-1", "msg", fold.MsgBody{Text: "the room"})
	for i, n := range []string{"eva", "ivan"} {
		s.Join(n)
		role(n, "tester")
		if i == 0 {
			fold.SaveRights(dir, fold.Rights{Card: map[string][]string{"e2e": {"tester"}, "e2e-kommo": {"tester"}}})
		}
	}
	mustPost(t, s, "eva", "T-1", "card", fold.CardBody{Fields: map[string]string{"e2e": "ok 5/5"}})
	mustPost(t, s, "ivan", "T-1", "card", fold.CardBody{Fields: map[string]string{"e2e-kommo": "ok 3/3"}})
	role("eva", "")
	role("ivan", "auditor")
	role("ivan", "builder")
	if back := openTest(t, dir); back.Card("T-1", "e2e") != "ok 5/5" || back.Card("T-1", "e2e-kommo") != "ok 3/3" {
		t.Fatalf("after a restart: e2e %q, e2e-kommo %q", back.Card("T-1", "e2e"), back.Card("T-1", "e2e-kommo"))
	}
	if _, err := tryPost(s, "ivan", "T-1", "card", fold.CardBody{Fields: map[string]string{"e2e": "ok"}}); err == nil {
		t.Fatal("a tester no more still sets e2e")
	}
}

// The roles an agent had come to a device whose Crew, older, had dropped them from its people.json, with the same date
// and so no newer than its own record; and an edit made there takes none of them off here.
func TestRolesHadReachADeviceThatDroppedThem(t *testing.T) {
	mac, pc := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	mac.fold.Devices[pc.fold.Owner.Pub], pc.fold.Devices[mac.fold.Owner.Pub] = true, true
	role := func(dir, r string) {
		t.Helper()
		if _, err := fold.SetPerson(dir, "eva", nil, nil, nil, &r); err != nil {
			t.Fatal(err)
		}
	}
	mac.Join("eva")
	role(mac.dir, "tester")
	mustPost(t, mac, "", "T-1", "msg", fold.MsgBody{Text: "the room"})
	if err := mac.SaveRights(fold.Rights{Card: map[string][]string{"e2e": {"tester"}}}); err != nil {
		t.Fatal(err)
	}
	mustPost(t, mac, "eva", "T-1", "card", fold.CardBody{Fields: map[string]string{"e2e": "ok 5/5"}})
	role(mac.dir, "auditor")
	old := fold.LoadPeople(mac.dir) // as a Crew with no Had keeps it, and sends it back
	eva := old["eva"]
	eva.Had = ""
	old["eva"] = eva
	pc.MergePeople(old)
	pc.MergeRights(fold.RightsVersions(mac.dir))
	if _, err := pc.Ingest(allLines(mac), "mac"); err != nil {
		t.Fatal(err)
	}
	if got := pc.Card("T-1", "e2e"); got != "" {
		t.Fatalf("set with no role known to let it: %q", got)
	}
	pc.MergePeople(fold.LoadPeople(mac.dir))
	if got := pc.Card("T-1", "e2e"); got != "ok 5/5" {
		t.Errorf("the older device, up to date again: e2e %q", got)
	}
	eva.Display, eva.Role, eva.At = "Эва", "", eva.At+1
	mac.MergePeople(map[string]fold.Person{"eva": eva})
	if p := fold.LoadPeople(mac.dir)["eva"]; p.Display != "Эва" || p.Had != "tester,auditor" || mac.Card("T-1", "e2e") != "ok 5/5" {
		t.Errorf("an edit from the older one: %+v, e2e %q", p, mac.Card("T-1", "e2e"))
	}
}

// What an agent on another device had no right to, written there before the
// rights came, is not set here, where the rights in force at its time forbid
// it: the whole card write, and the take. The human's write is set, and so is
// the agent's from before the rights were saved; once the rights reach the
// other device, it folds the same.
func TestRightsJudgeWhatAnotherDeviceWrote(t *testing.T) {
	a, b := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	a.fold.Devices[b.fold.Owner.Pub] = true
	b.Join("settings-1")
	b.now = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	mustPost(t, b, "", "T-0", "msg", fold.MsgBody{Text: "the room"})
	mustPost(t, b, "", "T-1", "msg", fold.MsgBody{Text: "the room"})
	b.now = func() time.Time { return time.Now().Add(-time.Minute) }
	mustPost(t, b, "settings-1", "T-0", "card", fold.CardBody{Fields: map[string]string{"ai": "early"}})
	if err := a.SaveRights(fold.Rights{Card: map[string][]string{"ai": {"auditor"}}, Lease: map[string][]string{"main4": {"builder"}}}); err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return time.Now().Add(time.Second) }
	mustPost(t, b, "settings-1", "T-1", "card", fold.CardBody{Fields: map[string]string{"ai": "ok", "branch": "x"}})
	mustPost(t, b, "settings-1", "builds", "lease", fold.LeaseBody{Op: "take", Res: "main4"})
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	leases := func(s *Store) int { st, _ := s.RoomState("builds", 1); return len(st.Leases) }
	if a.Card("T-1", "ai") != "" || a.Card("T-1", "branch") != "" || leases(a) != 0 {
		t.Fatalf("set without the right: ai %q, branch %q, leases %d", a.Card("T-1", "ai"), a.Card("T-1", "branch"), leases(a))
	}
	if a.Card("T-0", "ai") != "early" {
		t.Error("a write from before the rights was judged by them")
	}
	mustPost(t, b, "", "T-1", "card", fold.CardBody{Fields: map[string]string{"ai": "by the human"}})
	if _, err := a.Ingest(allLines(b), "peer"); err != nil {
		t.Fatal(err)
	}
	if a.Card("T-1", "ai") != "by the human" {
		t.Errorf("the human's write from another device: %q", a.Card("T-1", "ai"))
	}
	if err := b.MergeRights(fold.RightsVersions(a.dir)); err != nil {
		t.Fatal(err)
	}
	if b.Card("T-1", "branch") != "" || b.Card("T-1", "ai") != "by the human" || b.Card("T-0", "ai") != "early" || leases(b) != 0 {
		t.Errorf("b folds otherwise: branch %q, ai %q, %q, leases %d", b.Card("T-1", "branch"), b.Card("T-1", "ai"), b.Card("T-0", "ai"), leases(b))
	}
}

// An agent's writes on another device come at once, its role within a minute: the card shows them once the role is
// known, not at the next restart.
func TestARoleArrivingLaterLetsItsWritesIn(t *testing.T) {
	mac, pc := openTest(t, t.TempDir()), openTest(t, t.TempDir())
	mac.fold.Devices[pc.fold.Owner.Pub], pc.fold.Devices[mac.fold.Owner.Pub] = true, true
	mustPost(t, mac, "", "T-1", "msg", fold.MsgBody{Text: "the room"})
	if err := mac.SaveRights(fold.Rights{Card: map[string][]string{"e2e": {"tester"}}, Lease: map[string][]string{"stand": {"tester"}}}); err != nil {
		t.Fatal(err)
	}
	pc.MergeRights(fold.RightsVersions(mac.dir))
	pc.Ingest(allLines(mac), "mac")
	role := "tester"
	pc.Join("eva")
	fold.SetPerson(pc.dir, "eva", nil, nil, nil, &role)
	mustPost(t, pc, "eva", "T-1", "card", fold.CardBody{Fields: map[string]string{"e2e": "run 1/5"}})
	mustPost(t, pc, "eva", "stands", "lease", fold.LeaseBody{Op: "take", Res: "stand"})
	if _, err := mac.Ingest(allLines(pc), "pc"); err != nil {
		t.Fatal(err)
	}
	if got := mac.Card("T-1", "e2e"); got != "" {
		t.Fatalf("set before its role is known: %q", got)
	}
	if _, err := mac.MergePeople(fold.LoadPeople(pc.dir)); err != nil {
		t.Fatal(err)
	}
	if st, _ := mac.RoomState("stands", 1); mac.Card("T-1", "e2e") != "run 1/5" || len(st.Leases) != 1 {
		t.Fatalf("its role known: e2e %q, leases %+v", mac.Card("T-1", "e2e"), st.Leases)
	}
}

// In a room joined by invite the rights are its host's: the guest's own rules take nothing off its card, and an agent
// just invited writes there before the host's word on it is here, one not invited does not.
func TestAnotherPersonsRoomGoesByTheirRights(t *testing.T) {
	h := openTest(t, t.TempDir())
	h.Join("hostbot")
	mustPost(t, h, "hostbot", "r", "msg", fold.MsgBody{Text: "the room"})
	mustPost(t, h, "hostbot", "r", "card", fold.CardBody{Fields: map[string]string{"e2e": "ok 3/3"}})
	g := guestOf(t, h)
	if err := g.SaveRights(fold.Rights{Card: map[string][]string{"e2e": {"tester"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Ingest(allLines(h), "h"); err != nil {
		t.Fatal(err)
	}
	if got := g.Card("r", "e2e"); got != "ok 3/3" {
		t.Errorf("the host's card by the guest's rights: %q", got)
	}
	mustPost(t, g, "ga", "r", "msg", fold.MsgBody{Text: "here"})
	g.Join("gb")
	if _, err := tryPost(g, "gb", "r", "msg", fold.MsgBody{Text: "me too"}); err == nil || !strings.Contains(err.Error(), "is not let in there") {
		t.Errorf("one not invited: %v", err)
	}
}

// Rights saved on another device and arriving later judge from their date
// on: what came before them stays set, what came after is undone, and the
// next write is refused.
func TestRightsArrivingLaterJudgeFromTheirDate(t *testing.T) {
	a := openTest(t, t.TempDir())
	a.Join("settings-1")
	a.Join("pa")
	t0 := time.Now().Add(-time.Hour)
	a.now = func() time.Time { return t0 }
	mustPost(t, a, "", "T-1", "msg", fold.MsgBody{Text: "the room"})
	mustPost(t, a, "settings-1", "T-1", "card", fold.CardBody{Fields: map[string]string{"ai": "before"}})
	mustPost(t, a, "pa", "builds", "lease", fold.LeaseBody{Op: "take", Res: "m5", TTL: fold.MaxTTL})
	a.now = func() time.Time { return t0.Add(2 * time.Minute) }
	mustPost(t, a, "settings-1", "T-1", "card", fold.CardBody{Fields: map[string]string{"ai": "after"}})
	mustPost(t, a, "settings-1", "builds", "lease", fold.LeaseBody{Op: "take", Res: "main4", TTL: fold.MaxTTL})
	a.now = time.Now
	v := fold.RightsVersion{Rights: fold.Rights{Card: map[string][]string{"ai": {"auditor"}}, Lease: map[string][]string{"main4": {"builder"}, "m5": {"builder"}}}, At: t0.Add(time.Minute).UnixMilli()}
	if err := a.MergeRights([]fold.RightsVersion{v}); err != nil {
		t.Fatal(err)
	}
	st, _ := a.RoomState("builds", 1)
	if a.Card("T-1", "ai") != "before" || len(st.Leases) != 1 || st.Leases[0].Res != "m5" {
		t.Fatalf("ai %q, leases %+v", a.Card("T-1", "ai"), st.Leases)
	}
	if _, err := tryPost(a, "settings-1", "T-1", "card", fold.CardBody{Fields: map[string]string{"ai": "now"}}); err == nil || !strings.Contains(err.Error(), "@auditor") {
		t.Errorf("a write after them: %v", err)
	}
	// Rights of a device whose clock runs ahead are not in force here until then, and are not kept as the newest.
	late := fold.RightsVersion{Rights: fold.Rights{}, At: time.Now().Add(2 * entrySkew).UnixMilli()}
	if err := a.MergeRights([]fold.RightsVersion{late}); err != nil || len(fold.RightsVersions(a.dir)) != 1 {
		t.Errorf("rights dated ahead of this clock: %v, %d versions kept", err, len(fold.RightsVersions(a.dir)))
	}
}

// A room's card holds a few fields of its own beyond those Crew and the flows know; changing or clearing one is free.
func TestCardExtraFieldsLimit(t *testing.T) {
	s := openTest(t, t.TempDir())
	set := func(k, v string) error {
		_, err := tryPost(s, "", "R-1", "card", fold.CardBody{Fields: map[string]string{k: v}})
		return err
	}
	for i := range fold.ExtraFields {
		if err := set(fmt.Sprintf("x%d", i), "v"); err != nil {
			t.Fatal(err)
		}
	}
	if err := set("one-more", "v"); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("a sixth field of its own: %v", err)
	}
	for _, kv := range [][2]string{{"x0", "changed"}, {"branch", "main"}, {"x1", ""}, {"one-more", "now it fits"}} {
		if err := set(kv[0], kv[1]); err != nil {
			t.Errorf("%s=%s: %v", kv[0], kv[1], err)
		}
	}
}

func TestCardWaitOneLine(t *testing.T) {
	s := openTest(t, t.TempDir())
	set := func(v string) error {
		_, err := tryPost(s, "", "R-1", "card", fold.CardBody{Fields: map[string]string{"wait": v}})
		return err
	}
	if err := set("rasa: принять тикет"); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"- rasa: одно\n- QA: другое", strings.Repeat("ж", fold.WaitMax+1)} {
		if err := set(v); err == nil || !strings.Contains(err.Error(), "one line") {
			t.Errorf("wait %.20q: %v", v, err)
		}
	}
	if err := set(""); err != nil {
		t.Fatal(err)
	}
}

// What no writer may write, each said by its reason: taken, it would be signed and stay in the room on every device.
func TestWritesNoRoomTakes(t *testing.T) {
	s := openTest(t, t.TempDir())
	s.Join("bot")
	s.Join("bob")
	ask := mustPost(t, s, "bot", "r", "ask", fold.AskBody{Text: "go?", To: []string{"bob"}})
	msg := mustPost(t, s, "bot", "r", "msg", fold.MsgBody{Text: "hi"})
	task := mustPost(t, s, "bot", "r", "task", fold.TaskBody{Text: "build"})
	old := mustPost(t, s, "bot", "r", "ask", fold.AskBody{Text: "which?", To: []string{"bob"}})
	mustPost(t, s, "bob", "r", "answer", fold.AnswerBody{Ask: old.ID, Text: "main4"})
	type m = map[string]any
	sha := strings.Repeat("a", 64)
	for _, x := range []struct {
		as, room, kind string
		body           m
		want           string
	}{
		{"bot", "r", "msg", m{"text": " \n"}, "empty message"},
		{"bot", "r", "msg", m{"text": "x", "tto": []string{"bob"}}, "tto"},
		{"bot", "r", "msg", m{"text": "x", "files": []m{{"name": "a.png", "sha": sha}}}, "not uploaded here"},
		{"bot", "r", "msg", m{"text": "x", "files": []m{{"name": "ui.token", "sha": "../ui.token"}}}, "not uploaded here"},
		{"bot", "r", "msg", m{"text": "x", "thread": "ffffffff"}, "ffffffff"},
		{"bot", "r", "msg", m{"text": "x", "to": []string{"nobody"}}, "nobody"},
		{"bot", "r", "msg", m{"text": "x", "edits": "ffffffff"}, "ffffffff"},
		{"bot", "r", "msg", m{"text": "x", "edits": ask.ID}, "is not a message"},
		{"bot", "r", "msg", m{"edits": msg.ID, "files": []m{{"name": "a.png", "sha": sha}}}, "new text alone"},
		{"bot", "r", "msg", m{"text": "x", "edits": msg.ID, "files": []m{{"name": "a.png", "sha": sha}}}, "new text alone"},
		{"bot", "r", "msg", m{"text": "x", "edits": msg.ID, "to": []string{"bob"}}, "new text alone"},
		{"bot", "r", "msg", m{"text": "x", "edits": msg.ID, "thread": msg.ID}, "new text alone"},
		{"bot", "r", "ask", m{"text": " ", "to": []string{"bob"}}, "empty question"},
		{"bot", "r", "ask", m{"text": "x?", "tto": 1}, "tto"},
		{"", "r", "ask", m{"text": "x?"}, "say who is asked"},
		{"bot", "r", "ask", m{"text": "x?", "to": []string{"nobody"}}, "nobody"},
		{"bot", "r", "ask", m{"text": "x?", "options": strings.Split("abcdefghijk", "")}, "at most 10 options"},
		{"bot", "r", "ask", m{"text": "x?", "thread": "ffffffff"}, "ffffffff"},
		{"bot", "r", "ask", m{"text": "x?", "replaces": "ffffffff"}, "ffffffff"},
		{"bot", "r", "ask", m{"text": "x?", "replaces": msg.ID}, "is not a question"},
		{"bob", "r", "ask", m{"text": "x?", "replaces": ask.ID}, "is not your question"},
		{"bot", "r", "ask", m{"text": "x?", "replaces": old.ID}, "already answered by bob: main4"},
		{"bot", "r", "ask", m{"text": "go?", "to": []string{"bob"}}, "you already asked this"},
		{"bob", "r", "answer", m{"ask": ask.ID, "text": " "}, "empty answer"},
		{"bob", "r", "answer", m{"ask": ask.ID, "txt": "yes"}, "txt"},
		{"bob", "r", "answer", m{"ask": "ffffffff", "text": "yes"}, "ffffffff"},
		{"bob", "r", "answer", m{"ask": old.ID, "text": "yes"}, "already answered by bob: main4"},
		{"", "r", "answer", m{"ask": ask.ID, "text": "yes"}, "is addressed to bob"},
		{"bot", "r", "card", m{"fields": m{}}, "no card fields"},
		{"bot", "r", "card", m{"field": m{}}, "field"},
		{"", "r", "card", m{"fields": m{"": "x"}}, "key 1-64 chars"},
		{"", "r", "card", m{"fields": m{strings.Repeat("k", 65): "x"}}, "key 1-64 chars"},
		{"", "r", "card", m{"fields": m{"brief": strings.Repeat("x", 4097)}}, "up to 4 KiB"},
		{"", "r", "card", m{"fields": m{"topic": "one\ntwo"}}, "one line"},
		{"", "r", "card", m{"fields": m{"topic": strings.Repeat("ж", fold.TitleMax+1)}}, "one line"},
		{"bot", "r", "card", m{"fields": m{"step": "build"}}, "only the human or the orchestrator"},
		{"bot", "r", "card", m{"fields": m{"scheme": "a.json"}}, "only the human or the orchestrator"},
		{"bot", "r", "card", m{"fields": m{"pipeline": "crew"}}, "only the human or the orchestrator"},
		{"bot", "new", "card", m{"fields": m{"branch": "x"}}, "no room"},
		{"", "r", "card", m{"fields": m{"mr": "!1"}}, "set the card's ticket first"},
		{"bot", "r", "task", m{"state": "working"}, "needs a text"},
		{"bot", "r", "task", m{"txt": "x"}, "txt"},
		{"bot", "r", "task", m{"text": "x", "state": "done"}, "must be one of"},
		{"bot", "r", "task", m{"task": "ffffffff", "state": "completed"}, "ffffffff"},
		{"bot", task.ID, "task", m{"text": "x"}, "is a task of r"},
		{"bot", "r", "lease", m{"res": "m4", "op": "take", "ttl": -1}, "1s..24h"},
		{"bot", "r", "lease", m{"res": "m4", "op": "take", "ttl": fold.MaxTTL + 1}, "1s..24h"},
		{"bot", "r", "lease", m{"res": "m4", "op": "grab"}, "must be"},
		{"bot", "r", "lease", m{"res": "m4", "op": "release"}, "you do not hold"},
		{"bot", "r", "lease", m{"rez": "m4", "op": "take"}, "rez"},
		{"bot", "r", "pin", m{"entry": task.ID, "on": true}, "no message or question"},
		{"bot", "r", "pin", m{"entry": "ffffffff", "on": true}, "ffffffff"},
		{"bot", "r", "pin", m{"entri": msg.ID, "on": true}, "entri"},
		{"", "new", "mute", m{"on": true}, "no room"},
		{"", "r", "mute", m{"om": true}, "om"},
		{"bot", "r", "mute", m{"on": true}, "muted by their human"},
		{"bot", "r", "archive", m{"on": true}, "archived by their human"},
		{"bot", "r", "note", m{"text": "x"}, "unsupported kind"},
		{"bot", "", "msg", m{"text": "x"}, "which one"},
		{"bot", "a/b", "msg", m{"text": "x"}, "no spaces or slashes"},
		{"bot", "a b", "msg", m{"text": "x"}, "no spaces or slashes"},
		{"bot", "a\x01b", "msg", m{"text": "x"}, "no spaces or slashes"},
		{"bot", strings.Repeat("ж", 65), "msg", m{"text": "x"}, "64 characters at most"},
	} {
		if v, err := tryPost(s, x.as, x.room, x.kind, x.body); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s in %q as %q, %v: %v (#%s), want %q", x.kind, x.room, x.as, x.body, err, v.ID, x.want)
		}
	}
	if rs := s.Rooms(); len(rs) != 1 {
		t.Errorf("a write refused opened a room: %+v", rs)
	}
}

// An agent is named (EditPeople, asking the store who is known) while another device's people come in: neither waits for
// the other for good.
func TestPeopleComeInAsAnAgentIsNamed(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	merged := make(chan error, 1)
	fold.EditPeople(dir, func(map[string]fold.Person) error {
		go func() {
			_, err := s.MergePeople(map[string]fold.Person{"eva": {Role: "tester", At: 1}})
			merged <- err
		}()
		time.Sleep(50 * time.Millisecond) // it waits for the file by now
		known := make(chan bool, 1)
		go func() { known <- s.Known("eva") }()
		select {
		case <-known:
		case <-time.After(20 * time.Second):
			t.Error("the store is locked by one who waits for the file")
		}
		return nil
	})
	if err := <-merged; err != nil {
		t.Fatal(err)
	}
}

// A guest is in a room by their agents: with the last of them taken out they go too, and hear nothing more of it; with
// one still in, they stay.
func TestAGuestLeavesWithTheirLastAgent(t *testing.T) {
	s := openTest(t, t.TempDir())
	mustPost(t, s, "", "r", "msg", fold.MsgBody{Text: "hi"})
	key := func(c string) string { return strings.Repeat(c, 64) }
	for i, bot := range []string{"bobbot", "bobbot2"} {
		if err := s.Admit("r", "bob", key("b"), bot, key([]string{"c", "d"}[i])); err != nil {
			t.Fatal(err)
		}
	}
	in := func() (names string) {
		for _, k := range []string{"b", "c", "d"} {
			if s.fold.Room("r").Members[key(k)] {
				names += k
			}
		}
		return names
	}
	for _, c := range []struct {
		room, name string
		ok         bool
		left       string
	}{{"no-room", "bobbot", false, "bcd"}, {"r", "bob", false, "bcd"}, {"r", "bobbot", true, "bd"}, {"r", "bobbot", false, "bd"}, {"r", "nobody", false, "bd"}, {"r", "bobbot2", true, ""}} {
		if err := s.Leave(c.room, c.name); (err == nil) != c.ok || in() != c.left {
			t.Errorf("%s taken out of %s: %v, still in: %q, want %q", c.name, c.room, err, in(), c.left)
		}
	}
	if err := s.Admit("no-room", "bob", key("b"), "bobbot", key("c")); err == nil {
		t.Error("let into a room there is not")
	}
	old := fold.NewRoom(strings.Repeat("1", 32)) // from before a room's id came of its name
	old.Name, s.fold.Rooms[old.ID] = "legacy", old
	if err := s.Admit("legacy", "bob", key("b"), "bobbot", key("c")); err == nil {
		t.Error("let into a room their Crew cannot find by its name")
	}
}

// A folder link's reader hears what is said in the folder's rooms, as it is said and on coming back, and in no other.
func TestAFoldersListenerHearsItsRooms(t *testing.T) {
	s := openTest(t, t.TempDir())
	say := func(room string) { mustPost(t, s, "", room, "msg", fold.MsgBody{Text: room}) }
	for _, r := range []string{"epic", "sub", "deep", "payroll"} {
		say(r)
	}
	for room, head := range map[string]string{"sub": "epic", "deep": "epic/old"} {
		mustPost(t, s, "", room, "card", fold.CardBody{Fields: map[string]string{"folder": head}})
	}
	backlog, sb := s.Subscribe(Filter{Folder: "epic", Guest: true}, 0)
	defer s.Unsubscribe(sb)
	for _, r := range []string{"payroll", "deep", "epic"} {
		say(r)
	}
	heard := map[string]int{}
	for _, v := range backlog {
		if v.Kind == "msg" {
			heard[v.Room]++
		}
	}
	for len(sb.C) > 0 {
		heard[(<-sb.C).Room]++
	}
	if want := map[string]int{"epic": 2, "sub": 1, "deep": 2}; !maps.Equal(heard, want) {
		t.Errorf("heard %v, want %v", heard, want)
	}
}

// A holder whose lease ran out on a line hears it once, however many turns come after.
func TestAHolderHearsOnceThatItsLeaseRanOut(t *testing.T) {
	s := openTest(t, t.TempDir())
	at := time.Now()
	s.now = func() time.Time { return at }
	for _, n := range []string{"bot", "next", "third"} {
		s.Join(n)
		tryPost(s, n, "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 60})
	}
	told := func(name string) (n int) {
		for _, v := range s.mailbox[name] {
			if strings.Contains(string(v.Body), "m4") {
				n++
			}
		}
		return n
	}
	for i, want := range [][3]int{{0, 0, 0}, {1, 1, 0}, {1, 1, 1}} {
		s.mu.Lock()
		s.settle("m4")
		end := s.fold.TurnOf("m4", at.UnixMilli()).End
		if got := [3]int{told("bot"), told("next"), told("third")}; got != want {
			t.Errorf("step %d: told %v, want %v", i, got, want)
		}
		s.mu.Unlock()
		at = time.UnixMilli(end + 1000)
	}
}

// A write the disk refused is told so to its writer, is seen and heard by no one, and leaves nothing its retry or a
// restart trips on: taken for written, a message, an answer or a lease was gone with the next restart.
func TestAWriteThatDidNotLandIsSaid(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for _, n := range []string{"holder", "waiter", "member"} {
		s.Join(n)
		mustPost(t, s, n, "r", "msg", fold.MsgBody{Text: n})
	}
	ask := mustPost(t, s, "member", "r", "ask", fold.AskBody{Text: "go?", To: []string{"alice"}})
	mustPost(t, s, "holder", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	tryPost(s, "waiter", "r", "lease", fold.LeaseBody{Res: "m4", Op: "take", TTL: 600})
	key := func(c string) string { return strings.Repeat(c, 64) }
	if err := s.Admit("r", "bob", key("b"), "bobbot", key("c")); err != nil {
		t.Fatal(err)
	}
	was := verifyFeeds(t, dir)
	_, sb := s.Subscribe(Filter{}, s.Pos())
	defer s.Unsubscribe(sb)
	sync := s.fsync
	s.fsync = func(*os.File) error { return errors.New("no space left on device") }
	post := func(as, kind string, body any) func() error {
		return func() error { _, err := tryPost(s, as, "r", kind, body); return err }
	}
	acts := map[string]func() error{
		"a message":    post("", "msg", fold.MsgBody{Text: "lost"}),
		"an answer":    post("", "answer", fold.AnswerBody{Ask: ask.ID, Text: "yes"}),
		"a card":       post("member", "card", fold.CardBody{Fields: map[string]string{"work": "ok"}}),
		"a release":    post("holder", "lease", fold.LeaseBody{Res: "m4", Op: "release"}),
		"a lease":      post("member", "lease", fold.LeaseBody{Res: "m5", Op: "take", TTL: 600}),
		"a new room":   func() error { _, err := tryPost(s, "", "new", "msg", fold.MsgBody{Text: "x"}); return err },
		"an entry":     func() error { return s.Enter("member", []string{"r", "new"}) },
		"leaving":      func() error { return s.Leave("r", "member") },
		"a guest out":  func() error { return s.Leave("r", "bobbot") },
		"an invite":    func() error { return s.Admit("r", "carl", key("d"), "carlbot", key("e")) },
		"a removal":    func() error { return s.Drop("member") },
		"its lease":    func() error { return s.Drop("holder") },
		"its place":    func() error { return s.Drop("waiter") },
		"a first join": func() error { _, err := s.Join("late"); return err },
	}
	for what, act := range acts {
		if err := act(); err == nil || !strings.Contains(err.Error(), "no space") {
			t.Errorf("%s on a full disk: %v", what, err)
		}
	}
	if n := verifyFeeds(t, dir); n != was || len(sb.C) != 0 || s.Removed("member") {
		t.Errorf("%d lines, %d before; %d heard; removed %v", n, was, len(sb.C), s.Removed("member"))
	}
	s.fsync = sync
	for _, what := range []string{"a message", "an answer", "a card", "a lease", "a new room", "an entry", "an invite", "a first join", "a guest out", "a release", "its place", "its lease", "leaving", "a removal"} {
		if err := acts[what](); err != nil {
			t.Errorf("%s once there is room: %v", what, err)
		}
	}
	n := verifyFeeds(t, dir)
	st, _ := openTest(t, dir).RoomState("r", 100)
	if n <= was || !slices.ContainsFunc(st.Entries, func(v View) bool { return strings.Contains(string(v.Body), "lost") }) {
		t.Errorf("after a restart %d lines, %d before, and the message is not there", n, was)
	}
}
