// Package peer syncs rooms between devices. A node may listen for peers;
// any node may dial peers. A laptop behind NAT only dials: one connection
// carries both directions. Requests are signed by the node's human key and
// accepted only from listed keys; every entry is checked against its
// author's signature and feed chain, so a peer can delay or drop entries
// but never forge them.
//
// Plain HTTP over Tailscale only (OnTailnet), which encrypts: one's own
// devices neither dial nor take a peer off it.
// Another person's Crew syncs one room by invite: a guest the listener
// scopes to it, a dial that carries only it. Another device of one's own
// joins by a code from a device that listens.
package peer

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/store"
)

const (
	peerBatch = 1000
	peerSkew  = 2 * time.Minute
)

var listenRetry = 10 * time.Second

// peopleEvery: how often a device trades people.json with one it dials.
var peopleEvery = time.Minute

// peerSilence: a stream pings every 25 s; one this long without a line is no
// longer served.
var peerSilence = 90 * time.Second

// A peer's request is read within peerRead; a known key's large body gets
// time by its size, down to a poor link's pace, so the largest file arrives
// over a slow mobile link too.
var (
	peerRead       = 5 * time.Minute
	slowLink int64 = 16 << 10 // bytes a second
)

// readFor: how long a body of n bytes may take to arrive.
func readFor(n int64) time.Duration {
	return max(peerRead, time.Duration(n)*time.Second/time.Duration(slowLink))
}

// Node is this device's side of sync: the listener its other devices
// dial, its dials to them and to rooms joined by invite, and the guests an
// invite let into its rooms, whose sync the share listener serves.
type Node struct {
	s    *store.Store
	dir  string
	srv  *http.Server
	Addr string // the listener's, once it listens

	mu      sync.Mutex
	unheard string // why the listener is not up, while it is not
	peers   []*State
	ctx     context.Context
	guests  []Guest              // other people let into a room by invite, served on the share listener
	allow   []string             // the keys of this person's other devices the listener takes
	invites map[string]time.Time // a device's invite token -> when it runs out; a restart drops them
	told    map[string]time.Time // when a guest let out last came for the word of it
	catches map[string]func()    // a key that dialed and brings its feeds now -> what ends that (store.CatchUp)
	now     func() time.Time
}

// New gives the node of the store at dir; Start starts it.
func New(s *store.Store, dir string) *Node {
	return &Node{s: s, dir: dir, ctx: context.Background(), invites: map[string]time.Time{}, catches: map[string]func(){}, told: map[string]time.Time{}, now: time.Now}
}

// Start opens the peer listener and keeps a connection to every dial peer
// until ctx is done.
func (n *Node) Start(ctx context.Context) error {
	cfg, err := LoadConfig(n.dir)
	n.mu.Lock()
	n.ctx, n.guests, n.allow = ctx, cfg.Guests, cfg.Allow // a bad file ends no later join: its dial needs ctx
	n.mu.Unlock()
	if err != nil {
		return fmt.Errorf("peers.json: %w", err)
	}
	if cfg.Listen != "" {
		admit := func(k string) (*scope, bool) {
			n.mu.Lock()
			defer n.mu.Unlock()
			return nil, slices.Contains(n.allow, k)
		}
		mux := http.NewServeMux()
		mux.Handle("/", peerAuth(n.routes(), admit))
		mux.HandleFunc("POST /peer/join/{token}", n.join)
		n.srv = &http.Server{Handler: onlyTailnet(mux), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: peerRead} // a large file gets more (readFor)
		listen := func() error {
			ln, err := net.Listen("tcp", cfg.Listen)
			n.mu.Lock()
			defer n.mu.Unlock()
			if err != nil {
				n.unheard = err.Error()
				return err
			}
			n.Addr, n.unheard = ln.Addr().String(), ""
			go n.srv.Serve(ln)
			log.Printf("peers: listening on %s for %d key(s)", ln.Addr(), len(cfg.Allow))
			return nil
		}
		// At boot the tailnet address may come up after the daemon: keep
		// trying, and dial the other peers meanwhile.
		if err := listen(); err != nil {
			log.Printf("peer listen %s: %v; retrying every %s", cfg.Listen, err, listenRetry)
			go func() {
				t := time.NewTicker(listenRetry)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						if listen() == nil {
							return
						}
					}
				}
			}()
		}
	}
	for _, pd := range cfg.Dial {
		n.dial(pd)
	}
	return nil
}

// Unheard: why no other device can dial this one, "" when it can or listens for none.
func (n *Node) Unheard() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.unheard
}

// Close closes the listener.
func (n *Node) Close() {
	if n.srv != nil {
		n.srv.Close()
	}
}

// dial keeps a connection to one peer while the daemon runs.
func (n *Node) dial(pd Dial) {
	if pd.Room != "" {
		if err := n.s.SayHost(pd.Room); err != nil {
			log.Printf("room %s: %v", pd.Room, err)
		}
	}
	st := &State{Dial: pd}
	n.mu.Lock()
	n.peers = append(n.peers, st)
	ctx, stop := context.WithCancel(n.ctx)
	st.stop = stop
	n.mu.Unlock()
	set := func(f func(*State)) { n.mu.Lock(); f(st); n.mu.Unlock() }
	p := newPeerClient(n.s, n.dir, pd)
	go func() {
		wait := time.Second
		logged := "" // a peer that stays down the same way is logged once; crew peer shows it still
		for ctx.Err() == nil {
			err := p.syncOnce(ctx, set)
			if ctx.Err() != nil {
				return
			}
			set(func(st *State) {
				if st.Connected {
					wait, logged = time.Second, ""
				}
				st.Connected, st.Error = false, err.Error()
			})
			if err.Error() != logged {
				logged = err.Error()
				log.Printf("peer %s: %v; retry in %s", pd.Addr, err, wait)
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
			}
			wait = min(wait*2, time.Minute)
		}
	}()
}

// guestScope: what another person's key reaches, when an invite let it in.
func (n *Node) guestScope(pub string) (*scope, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	sc := &scope{rooms: map[string]string{}, authors: map[string]bool{}}
	for _, g := range n.guests {
		if g.Pub == pub {
			sc.rooms[journal.RoomID(g.Room)] = g.Room
			sc.authors[g.Pub], sc.authors[g.Agent] = true, true
		}
	}
	return sc, len(sc.rooms) > 0
}

// GuestHandler serves guests their rooms' sync, on the share listener.
// One let out while their device was off gets the word of it with their next heads, and that alone; so once an hour.
func (n *Node) GuestHandler() http.Handler {
	routes := n.routes()
	return peerAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(scopeOf(r).rooms) == 0 && r.URL.Path != "/peer/heads" { // else they might leave files here till they ask
			http.Error(w, "unknown key", http.StatusForbidden)
			return
		}
		routes.ServeHTTP(w, r)
	}), func(pub string) (*scope, bool) {
		sc, in := n.guestScope(pub)
		sc.out = slices.DeleteFunc(n.s.LetOut(pub), func(id string) bool { return sc.rooms[id] != "" })
		n.mu.Lock()
		defer n.mu.Unlock()
		return sc, in || len(sc.out) > 0 && n.now().Sub(n.told[pub]) > time.Hour
	})
}

// HasGuests: whether an invite let anyone in, so the share listener is needed.
func (n *Node) HasGuests() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.guests) > 0
}

// States: each dial and how it stands.
func (n *Node) States() []State {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]State, 0, len(n.peers))
	for _, p := range n.peers {
		out = append(out, *p)
	}
	return out
}

// edit changes peers.json, and the guests and keys the listeners take here
// at once.
func (n *Node) edit(f func(*Config)) (Config, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	cfg, err := LoadConfig(n.dir)
	if err != nil {
		return cfg, err
	}
	f(&cfg)
	if err := SaveConfig(n.dir, cfg); err != nil {
		return cfg, err
	}
	n.guests, n.allow = cfg.Guests, cfg.Allow
	return cfg, nil
}

// AddGuest lets a guest's key reach their room.
func (n *Node) AddGuest(g Guest) error {
	_, err := n.edit(func(c *Config) { c.Guests = append(c.Guests, g) })
	return err
}

// DropGuest lets out of a room the guest whose agent this is.
func (n *Node) DropGuest(room, pub string) error {
	_, err := n.edit(func(c *Config) {
		c.Guests = slices.DeleteFunc(c.Guests, func(g Guest) bool { return g.Room == room && g.Agent == pub })
	})
	return err
}
