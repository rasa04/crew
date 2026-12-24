package peer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
)

// A code is a stranger's word on whom this daemon calls: one cut, of another kind, with no token or with an address that
// is none asks nobody.
func TestACodeThatIsNone(t *testing.T) {
	token := strings.Repeat("A", 26)
	good := Invite{Addrs: []string{"10.0.0.2:7880"}, Room: "r", Token: token}
	if c, err := ParseInvite(" " + encode(invitePrefix, good) + "\n"); err != nil || c.Room != "r" || c.Token != token || !slices.Equal(c.Addrs, good.Addrs) {
		t.Fatalf("a good one: %+v %v", c, err)
	}
	code := encode(invitePrefix, good)
	bad := map[string]string{"nothing": "", "a device's": encode(devicePrefix, good), "no prefix": strings.TrimPrefix(code, invitePrefix), "cut": code[:len(code)-9], "not base64": invitePrefix + "!!"}
	for what, c := range map[string]Invite{"no address": {Room: "r", Token: token}, "no token": {Addrs: good.Addrs, Room: "r"}, "a token that is a path": {Addrs: good.Addrs, Token: "../../" + token},
		"no port": {Addrs: []string{"10.0.0.2"}, Token: token}, "a path": {Addrs: []string{"10.0.0.2:80/x"}, Token: token}, "a login": {Addrs: []string{"me@10.0.0.2:80"}, Token: token},
		"one good and one not": {Addrs: []string{"10.0.0.2:7880", "x"}, Token: token}} {
		bad[what] = encode(invitePrefix, c)
	}
	for what, code := range bad {
		if c, err := ParseInvite(code); err == nil {
			t.Errorf("%s: %+v", what, c)
		}
	}
	n := joiner(t)
	for what, code := range map[string]string{"no key": encode(devicePrefix, good), "its own": encode(devicePrefix, Invite{Addrs: good.Addrs, Pub: n.s.OwnerKey(), Token: token}), "a room's": code} {
		if _, err := n.JoinDevice(code); err == nil || !strings.Contains(err.Error(), "code") {
			t.Errorf("a device joined by a code with %s: %v", what, err)
		}
	}
}

// What the inviter's address answers counts when it is a Crew's, for the room of the code: any other keeps nothing. Two
// rooms of one host are two dials, and the first goes on when the second comes.
func TestWhatAnInviteLeaves(t *testing.T) {
	key, token := strings.Repeat("b", 64), strings.Repeat("A", 26)
	status, say := http.StatusOK, map[string]string{}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/join") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(say)
	}))
	defer host.Close()
	n := joiner(t)
	if err := n.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	join := func(room string) error {
		_, err := n.JoinByInvite(InviteCode([]string{host.URL}, room, token), "bot")
		return err
	}
	dials := func() (rooms []string) {
		cfg, _ := LoadConfig(n.dir)
		for _, d := range cfg.Dial {
			rooms = append(rooms, d.Room)
		}
		return rooms
	}
	for what, answer := range map[string]map[string]string{"no key": {"room": "r1"}, "a short key": {"pub": key[:62], "room": "r1"}, "another room": {"pub": key, "room": "r9"}, "no room": {"pub": key}} {
		if say = answer; join("r1") == nil || len(dials()) != 0 || n.s.Hosted("r1") {
			t.Errorf("%s: joined, dials %v", what, dials())
		}
	}
	say = map[string]string{"pub": key, "name": "bob", "room": "r1"}
	if status = http.StatusConflict; join("r1") == nil || len(dials()) != 0 {
		t.Errorf("a refusal: joined, dials %v", dials())
	}
	status = http.StatusOK
	for _, room := range []string{"r1", "r2", "r1"} {
		if say["room"] = room; join(room) != nil || !n.s.Hosted(room) {
			t.Fatalf("%s: not joined", room)
		}
	}
	if got := dials(); !slices.Equal(got, []string{"r2", "r1"}) {
		t.Errorf("dials after r1, r2 and r1 again: %v", got)
	}
	if st := n.States(); len(st) != 2 {
		t.Errorf("%d dials run", len(st))
	}
	storetest.MustPost(t, n.s, "", "mine", "msg", fold.MsgBody{Text: "a word of my own"})
	if say["room"] = "mine"; join("mine") == nil || n.s.Hosted("mine") {
		t.Error("a room of this person's own became another's")
	}
}

// Let out of a room, a guest's agent takes no other agent's place there with it, nor its own in another room.
func TestDropGuestIsOneAgentInOneRoom(t *testing.T) {
	n := joiner(t)
	all := []Guest{{Pub: "p", Agent: "a", Room: "r1"}, {Pub: "p", Agent: "b", Room: "r1"}, {Pub: "p", Agent: "a", Room: "r2"}}
	for _, g := range all {
		if err := n.AddGuest(g); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.DropGuest("r1", "a"); err != nil {
		t.Fatal(err)
	}
	cfg, _ := LoadConfig(n.dir)
	if !slices.Equal(cfg.Guests, all[1:]) || !slices.Equal(n.guests, all[1:]) {
		t.Errorf("left: %+v, in use %+v", cfg.Guests, n.guests)
	}
}

// Of what the inviting device says of its person's others, only keys are kept, each once, and never this device's own; the devices joined before stay.
func TestDevicesKeysAreKept(t *testing.T) {
	a, b := listening(t, "127.0.0.1:0"), joiner(t)
	k := strings.Repeat("c", 64)
	if _, err := a.edit(func(c *Config) { c.Allow = []string{k, "not a key", b.s.OwnerKey()} }); err != nil {
		t.Fatal(err)
	}
	before := []Dial{{Addr: "10.0.0.9:7880", Pub: strings.Repeat("d", 64)}} // another device, joined earlier
	if err := SaveConfig(b.dir, Config{Allow: []string{k}, Dial: before}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		code, err := a.InviteDevice()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.JoinDevice(code); err != nil {
			t.Fatal(err)
		}
	}
	if cfg, _ := LoadConfig(b.dir); !slices.Equal(cfg.Allow, []string{k}) || len(cfg.Dial) != 2 || cfg.Dial[0] != before[0] || cfg.Dial[1].Pub != a.s.OwnerKey() {
		t.Errorf("the joined device keeps %+v", cfg)
	}
}
