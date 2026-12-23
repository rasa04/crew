package store

import (
	"fmt"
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
