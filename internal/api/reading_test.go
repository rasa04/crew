package api

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"reflect"
	"testing"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store"
)

// put: the entries of a reading, as a page that had was puts them together, and how many came whole.
func put(was, got []any) (out []any, whole int) {
	out = []any{}
	for _, v := range got {
		if run, ok := v.([]any); ok {
			from, n := int(run[0].(float64)), int(run[1].(float64))
			out = append(out, was[from:from+n]...)
		} else {
			out, whole = append(out, v), whole+1
		}
	}
	return out, whole
}

// An entry read before comes again once it reads otherwise, its author renamed or its question come after it, and those
// that stand elsewhere now are put where they stand.
func TestAReadingTellsEntriesByAllTheyReadAs(t *testing.T) {
	var l readings
	read := func(had string, vs []store.View) (string, []any) {
		raw, err := json.Marshal(l.since(&store.RoomState{Entries: vs}, []string{had}))
		var got struct {
			Reading string
			Entries []any
		}
		if err != nil || json.Unmarshal(raw, &got) != nil {
			t.Fatal(err, string(raw))
		}
		return got.Reading, got.Entries
	}
	a, b, c, d := store.View{ID: "a", From: "ann"}, store.View{ID: "b", From: "ann"}, store.View{ID: "c", From: "bob"}, store.View{ID: "d", From: "bob"}
	renamed := b
	renamed.From = "anna"
	had, was := read("", []store.View{a, b, c, d})
	for what, tc := range map[string]struct {
		now  []store.View
		sent int
	}{
		"nothing new":       {[]store.View{a, b, c, d}, 0},
		"renamed":           {[]store.View{a, renamed, c, d}, 1},
		"one gone":          {[]store.View{a, b, d}, 0},
		"in another order":  {[]store.View{c, d, a, b}, 0},
		"one come mid-room": {[]store.View{a, b, renamed, c, d}, 1},
	} {
		_, sent := read(had, tc.now)
		got, n := put(was, sent)
		if _, want := read("", tc.now); !reflect.DeepEqual(got, want) || n != tc.sent {
			t.Errorf("%s: %d sent whole, put together\n%v\nit is\n%v", what, n, got, want)
		}
	}
}

// A page that says what it has of a room is sent the rest alone, and puts together what a whole reading gives, whatever
// happened meanwhile: said, edited, answered, pinned, someone taken out, a restart of the daemon, more read further back.
func TestARoomReadOnIsTheRoomReadWhole(t *testing.T) {
	d, c := startTest(t)
	seed := rand.Uint64()
	defer func() {
		if t.Failed() {
			t.Log("seed", seed)
		}
	}()
	rnd := rand.New(rand.NewPCG(seed, 0))
	people := []string{"", "ann", "bob"}
	for _, n := range people[1:] {
		c.Post("/api/join", map[string]any{"name": n, "rooms": []string{"r"}}, nil)
	}
	type page struct {
		get     func(path string, out any) error
		limit   int
		reading string
		entries []any
	}
	whole := 0 // entries sent whole
	read := func(p *page) {
		t.Helper()
		path := fmt.Sprintf("/api/room?name=r&limit=%d", p.limit)
		var got, want map[string]any
		if err := p.get(path+"&had="+url.QueryEscape(p.reading), &got); err != nil {
			t.Fatal(err)
		}
		if err := p.get(path, &want); err != nil {
			t.Fatal(err)
		}
		entries, n := put(p.entries, got["entries"].([]any))
		p.reading, p.entries, whole = got["reading"].(string), entries, whole+n
		got["entries"] = entries
		if delete(got, "reading"); !reflect.DeepEqual(got, want) {
			t.Fatalf("read on, the room is\n%v\nwhole it is\n%v", got, want)
		}
	}
	say := func(as, kind string, body any) string {
		v, err := c.Write(as, "r", kind, body)
		if err != nil {
			t.Log(kind, body, err)
		}
		return v.ID
	}
	link := shareLink(t, d, c, "r")
	owner := func(path string, out any) error { return c.Get(path, out) }
	guest := func(path string, out any) error {
		code, body := httpGet(t, link+path)
		if code != 200 {
			return fmt.Errorf("%d %s", code, body)
		}
		return json.Unmarshal([]byte(body), out)
	}
	pages := []*page{{get: owner, limit: 40}, {get: owner, limit: 40}, {get: guest, limit: 40}, {get: owner, limit: 10}}
	said, asks := map[string][]string{}, []string{}
	for i := range 120 {
		as := people[rnd.IntN(len(people))]
		switch k := rnd.IntN(20); {
		case k < 9:
			said[as] = append(said[as], say(as, "msg", fold.MsgBody{Text: fmt.Sprint("words <&> ", i), To: []string{"ann"}}))
		case k < 11 && len(said[as]) > 0:
			say(as, "msg", fold.MsgBody{Text: fmt.Sprint("newer words ", i), Edits: said[as][rnd.IntN(len(said[as]))]})
		case k < 13:
			asks = append(asks, say("ann", "ask", fold.AskBody{Text: fmt.Sprint("question ", i), Options: []string{"yes", "no"}}))
		case k < 15 && len(asks) > 0:
			say("", "answer", fold.AnswerBody{Ask: asks[0], Text: "yes"})
			asks = asks[1:]
		case k < 16 && len(said[""]) > 0:
			say("", "pin", fold.PinBody{Entry: said[""][rnd.IntN(len(said[""]))], On: rnd.IntN(2) == 0})
		case k < 17:
			say(as, "card", fold.CardBody{Fields: map[string]string{"wait": fmt.Sprint("step ", i)}})
		case k < 18:
			c.Post("/api/leave", map[string]string{"room": "r", "name": "bob"}, nil)
		case k < 19:
			pages[rnd.IntN(len(pages))].limit += 15 // its reader scrolled up
		default:
			d.reads = readings{} // what a restart leaves of them
		}
		for _, p := range pages {
			if rnd.IntN(3) > 0 {
				read(p)
			}
		}
	}
	for range 2 { // the second time there is nothing new
		whole = 0
		for _, p := range pages {
			read(p)
		}
	}
	if whole > 0 {
		t.Errorf("%d entries sent whole to pages that had them all", whole)
	}
	say("", "msg", fold.MsgBody{Text: "one more"})
	if read(pages[0]); whole != 1 {
		t.Errorf("one message said, %d sent", whole)
	}
	if n := len(d.reads.by); n != len(d.reads.names) || n > 200 {
		t.Errorf("%d readings kept, %d in line", n, len(d.reads.names))
	}
}
