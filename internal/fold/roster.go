package fold

// Who a key is: this device's own identities, the names and kinds member
// entries gave the rest, whose agents they are, this person's other devices,
// the hosts of rooms joined by invite, and other people.

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/rasa04/crew/internal/journal"
)

// Ident is an identity of this device; the private half of its key stays
// with the store.
type Ident struct {
	Name string
	Kind string
	Pub  string
}

// Roster is who keys are, as this device knows them.
type Roster struct {
	Owner   *Ident            // this device's human
	Idents  map[string]*Ident // this device's identities by name
	Names   map[string]string // pub -> name
	Kinds   map[string]string // pub -> human | agent | loop
	OwnerOf map[string]string // agent pub -> its human's pub
	Devices map[string]bool   // this person's other devices (peers.json): they vouch for members
	Hosts   map[string]string // room id -> the key of the person whose room this device joined by invite, or another of this person's did
	Away    map[string]bool   // of those rooms, the ones another device joined: nothing said on this one reaches their host
	Other   map[string]bool   // keys of other people: guests let into a room, and a host's side
	Side    map[string]string // a key the host of a room joined by invite vouched for as their own -> that host
	Guests  map[string]bool   // keys let into a room here: whose they are is not for the host of another to say
}

func NewRoster() Roster {
	return Roster{
		Idents:  map[string]*Ident{},
		Names:   map[string]string{},
		Kinds:   map[string]string{},
		OwnerOf: map[string]string{},
		Devices: map[string]bool{},
		Hosts:   map[string]string{},
		Away:    map[string]bool{},
		Other:   map[string]bool{},
		Side:    map[string]string{},
		Guests:  map[string]bool{},
	}
}

func (r *Roster) Known(n string) bool { return r.PubOf(n) != "" }

func (r *Roster) KnownNames() []string {
	return slices.Compact(slices.Sorted(maps.Values(r.Names)))
}

func (r *Roster) Name(pub string) string {
	if n, ok := r.Names[pub]; ok {
		return n
	}
	return journal.Short(pub)
}

// SameHuman tells whether two keys belong to the same person: one key, one
// human name, or this person's devices, whatever their login names, or in a
// room joined by invite those its host vouched for.
// ponytail: a person is a human name, and every device of theirs has its own
// key under it; fine among one's own synced devices, teams need device keys
// certified by the person's key.
func (r *Roster) SameHuman(a, b string) bool {
	mine := func(k string) bool { return k == r.Owner.Pub || r.Devices[k] }
	human := func(k string) bool { return r.Kinds[k] == "human" }
	side := func(k string) string {
		if r.Guests[k] {
			return k
		}
		return cmp.Or(r.Side[k], k)
	}
	return a == b || (b != "" && human(a) && r.Names[a] == r.Names[b] && !r.Other[a] && !r.Other[b]) || mine(a) && mine(b) ||
		human(a) && human(b) && side(a) == side(b)
}

// SamePerson: two keys, a device's or an agent's, of the same human.
func (r *Roster) SamePerson(a, b string) bool {
	return r.Mine(a) && r.Mine(b) || r.SameHuman(cmp.Or(r.OwnerOf[a], a), cmp.Or(r.OwnerOf[b], b))
}

// SameWriter: a's words are b's to edit: the person on any device of theirs, an agent by its name on any of its person's.
func (r *Roster) SameWriter(a, b string) bool {
	return r.SameHuman(a, b) || r.Names[a] == r.Names[b] && r.SamePerson(a, b)
}

// Mine: a key of this person, a device's or an agent's of theirs.
func (r *Roster) Mine(k string) bool {
	if k == "" {
		return false
	}
	for _, id := range r.Idents {
		if id.Pub == k {
			return true
		}
	}
	o := cmp.Or(r.OwnerOf[k], k)
	return o == r.Owner.Pub || r.Devices[o]
}

// Meant: whether recipients to name pub's participant, under whatever name:
// a person is one under each device's login.
func (r *Roster) Meant(to []string, pub string) bool {
	return pub != "" && slices.ContainsFunc(to, func(n string) bool { // "all" is no one's name: PubOf would walk every name for it
		p := ""
		if n != "all" {
			p = r.PubOf(n)
		}
		return p != "" && r.SameHuman(p, pub)
	})
}

func (r *Roster) PubOf(name string) string {
	if id := r.Idents[name]; id != nil {
		return id.Pub
	}
	for pub, n := range r.Names {
		if n == name {
			return pub
		}
	}
	return ""
}

// Reserved: a name no participant takes: "all" is everyone in a room, and "crew" signs Crew's own notices.
func Reserved(name string) bool {
	return strings.EqualFold(name, "all") || strings.EqualFold(name, "crew")
}

// ownPerson: name reads as this person's: their word is a request to the agents here.
func (r *Roster) ownPerson(name string) bool {
	for pub, n := range r.Names {
		if (pub == r.Owner.Pub || r.Devices[pub]) && strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// Local: pub's identity when it is on this device.
func (r *Roster) Local(pub string) *Ident {
	if id := r.Idents[r.Names[pub]]; id != nil && id.Pub == pub {
		return id
	}
	return nil
}
