package fold

import (
	"testing"
	"testing/synctest"
	"time"
)

// A lease that ends on another day says the day: «until 03:53» of tomorrow read as ten minutes away, and one asked
// again every ten minutes for a day.
func TestALeaseOfAnotherDaySaysItsDay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // its clock: midnight UTC, 2000-01-01
		time.Sleep(180 * 24 * time.Hour) // midsummer: west of Greenwich the bubble's first day is the last of 1999, and a day on is another year
		at := func(d time.Duration) int64 { return time.Now().Add(d).UnixMilli() }
		for _, c := range []struct {
			until int64
			want  string
		}{
			{at(10 * time.Minute), "m4 is leased by eva until " + time.Now().Add(10*time.Minute).Format("15:04")},
			{at(24*time.Hour + 10*time.Minute), "m4 is leased by eva until " + time.Now().Add(24*time.Hour+10*time.Minute).Format("01-02 15:04")},
			{at(366*24*time.Hour + 10*time.Minute), "m4 is leased by eva until " + time.Now().Add(366*24*time.Hour+10*time.Minute).Format("2006-01-02 15:04")},
		} {
			if got := (&BusyError{Res: "m4", Holder: "eva", Until: c.until}).Error(); got != c.want {
				t.Errorf("%q, want %q", got, c.want)
			}
		}
	})
}

// Two devices apart each lease m4 in a room of their own: the take that came later onto a lease still held never held,
// not once that one ends either; one taken after the other was let go, or ran out, holds.
func TestALeaseOfTwoRooms(t *testing.T) {
	const minute = int64(time.Minute / time.Millisecond)
	for _, c := range []struct {
		what   string
		a, b   *Lease
		at     int64 // min
		holder string
		last   string
	}{
		{"both live", &Lease{Until: 60}, &Lease{From: 10, Until: 70}, 20, "eva", ""},
		{"the first ran out", &Lease{Until: 60}, &Lease{From: 10, Until: 70}, 65, "", "eva"},
		{"the first let go while both ran", &Lease{Until: 60, Gone: 5, GoneAt: 30}, &Lease{From: 10, Until: 70}, 40, "", "eva"},
		{"taken after the first was let go", &Lease{Until: 60, Gone: 2, GoneAt: 5}, &Lease{From: 10, Until: 70}, 20, "karp", "eva"},
		{"taken after the first ran out", &Lease{Until: 60}, &Lease{From: 61, Until: 120}, 70, "karp", "eva"},
		{"both over", &Lease{Until: 60}, &Lease{From: 61, Until: 120}, 130, "", "karp"},
	} {
		f := New("")
		f.Owner = &Ident{Name: "rasa", Pub: "R"}
		f.Idents = map[string]*Ident{"karp": {Name: "karp", Pub: "K"}}
		f.Names = map[string]string{"E": "eva", "K": "karp"}
		c.a.Holder, c.a.Since, c.b.Holder, c.b.Since = "E", 1, "K", 3
		for id, l := range map[string]*Lease{"a": c.a, "b": c.b} {
			l.From, l.Until, l.GoneAt = l.From*minute, l.Until*minute, l.GoneAt*minute
			f.Rooms[id] = NewRoom(id)
			if l.Gone != 0 {
				f.Rooms[id].past["m4"] = []*Lease{l}
			} else {
				f.Rooms[id].Leases["m4"] = l
			}
		}
		name := func(l *Lease) string {
			if l == nil {
				return ""
			}
			return f.Name(l.Holder)
		}
		if live, last := f.grants("m4", c.at*minute); name(live.Lease) != c.holder || name(last.Lease) != c.last {
			t.Errorf("%s: held by %q, last by %q; want %q, %q", c.what, name(live.Lease), name(last.Lease), c.holder, c.last)
		}
		if own := f.OwnLeases(f.Rooms["b"], c.at*minute); (len(own) == 1) != (c.holder == "karp") {
			t.Errorf("%s: held here in b: %v", c.what, own)
		}
		if own := f.OwnLeases(f.Rooms["a"], c.at*minute); len(own) != 0 { // eva is no one of this device
			t.Errorf("%s: held here in a: %v", c.what, own)
		}
	}
}

// Who stands in line: each by a wait of their own while it lasts, and out of it by their own word or by their person's
// for a turn that is over. Another's word moves no one.
func TestLineIsMovedByItsOwn(t *testing.T) {
	const turn = int64(TurnTime / time.Millisecond)
	f := New("")
	f.Owner = &Ident{Name: "rasa", Pub: "R"}
	f.Devices["PC"] = true
	f.Names = map[string]string{"E": "eva", "K": "karp", "B": "bob"}
	f.OwnerOf = map[string]string{"E": "R", "K": "R"}
	f.Rooms["r"] = NewRoom("r")
	for _, c := range []struct {
		what string
		evs  []LineEv
		at   int64
		want string
	}{
		{"asked", []LineEv{{pub: "E", by: "E"}, {pub: "K", by: "K", lamport: 1}}, 1, "eva karp "},
		{"a day ago", []LineEv{{pub: "E", by: "E"}}, waitTTL + 1, ""},
		{"asked for by another", []LineEv{{pub: "E", by: "PC"}}, 1, ""},
		{"passed by its person's other device", []LineEv{{pub: "E", by: "E"}, {pub: "E", by: "PC", lamport: 1, ts: 1, out: true, pass: turn}}, turn + 1, ""},
		{"passed by another person", []LineEv{{pub: "E", by: "E"}, {pub: "E", by: "B", lamport: 1, ts: 1, out: true, pass: turn}}, turn + 1, "eva "},
		{"asked again since the turn that was passed", []LineEv{{pub: "E", by: "E", ts: 9}, {pub: "E", by: "PC", lamport: 1, ts: 1, out: true, pass: turn}}, turn + 1, "eva "},
	} {
		f.Rooms["r"].Lines["m4"] = c.evs
		q, _, _ := f.Line("m4", c.at)
		got := ""
		for _, w := range q {
			got += f.Name(w.Pub) + " "
		}
		if got != c.want {
			t.Errorf("%s: in line %q, want %q", c.what, got, c.want)
		}
	}
	f.Rooms["r"].Lines["m4"] = []LineEv{{pub: "E", by: "E", ts: 5}}
	if turnOf := f.TurnOf("m4", 6); turnOf.Head != 0 || turnOf.End != 5+turn || turnOf.Why != "" {
		t.Errorf("the turn of the first to ask, of what nobody held: %+v", turnOf)
	}
	room := f.Rooms["r"]
	room.Leases["m4"] = &Lease{Holder: "E", Until: 10}
	if LeaseIn(nil, "m4", 9) != nil || LeaseIn(room, "m4", 9) == nil || LeaseIn(room, "m4", 10) != nil {
		t.Error("a lease is one until it runs out, and not after")
	}
}
