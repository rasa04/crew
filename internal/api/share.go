package api

// Read-only links to one room, for people who are not your devices: a browser
// page with the room's feed, live, and nothing to write with. They are served
// on a listener of their own on this machine's network addresses, each link
// guarded by a random token; links run out and can be revoked.
//
// An invite is a code for a developer with a Crew of their own: once, for
// one agent of theirs. It carries this machine's addresses, the room and the
// password to come in by; their daemon posts their keys to the first address
// that answers, this one lets them into the room as guests and serves them
// that room's sync on this listener, while theirs dials it for that room alone.
//
// ponytail: plain HTTP, like peer sync — on an open Wi-Fi a neighbour could
// read the room; serve it over a tailnet, or add TLS, when that matters.

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/web"
)

type Share struct {
	Room   string   `json:"room"`
	Token  string   `json:"token,omitempty"`
	Until  int64    `json:"until"`
	From   int64    `json:"from,omitempty"`   // a link without the history: what came before it stays out
	Invite bool     `json:"invite,omitempty"` // a one-time invite for another person's agent, not a page to read
	URLs   []string `json:"urls,omitempty"`   // in a listing for the page, never stored
	Code   string   `json:"code,omitempty"`   // an invite's code, the same
	Seeing int      `json:"seeing,omitempty"` // how many of a link's tabs are in sight now: picked, not just open
	Tree   bool     `json:"tree,omitempty"`   // the folder the room heads goes with it, its folders and rooms, as they come and go
}

// seeingFor: a tab in sight says so every 20 s, so one that said nothing for 45 s is gone.
const seeingFor = 45 * time.Second

const defaultShare = 8 * time.Hour

func sharesPath(dir string) string { return filepath.Join(dir, "shares.json") }

func (d *Daemon) loadShares() error {
	if err := platform.LoadJSON(sharesPath(d.Dir), &d.shares); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("shares: %v", err) // the links are gone, the guests' sync is not
	}
	for i := range d.shares { // one made by the room's title before links went by its name
		d.shares[i].Room = roomOf(d.Store, d.shares[i].Room)
	}
	if len(d.liveShares(false)) > 0 || d.peers.HasGuests() || len(d.Store.LetOut("")) > 0 {
		return d.listenShares()
	}
	return nil
}

// saveShares keeps the live links; d.shareMu is held. One stopped but not
// written so would work again once Crew restarts.
func (d *Daemon) saveShares() error {
	now := time.Now().UnixMilli()
	live := d.shares[:0]
	for _, sh := range d.shares {
		if sh.Until > now {
			live = append(live, sh)
		}
	}
	d.shares = live
	if err := platform.SaveJSON(sharesPath(d.Dir), d.shares); err != nil {
		log.Printf("shares: %v", err)
		return fmt.Errorf("this holds only until Crew restarts, it was not written: %w", err)
	}
	return nil
}

// liveShares lists the links that still work; with urls only for the page,
// which is the human — tools over the socket see rooms and times.
func (d *Daemon) liveShares(urls bool) []Share {
	var hosts []string
	if urls {
		hosts = d.hosts() // probes the network: before the lock
	}
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	now, out := time.Now().UnixMilli(), []Share{}
	for _, sh := range d.shares {
		if sh.Until > now {
			v := Share{Room: sh.Room, Until: sh.Until, From: sh.From, Invite: sh.Invite, Tree: sh.Tree}
			for _, at := range d.viewers[sh.Token] {
				if now-at < seeingFor.Milliseconds() {
					v.Seeing++
				}
			}
			if sh.Invite && urls {
				v.Code = peer.InviteCode(hosts, sh.Room, sh.Token)
			}
			for _, h := range hosts {
				if !sh.Invite {
					v.URLs = append(v.URLs, h+"/s/"+sh.Token)
				}
			}
			out = append(out, v)
		}
	}
	return out
}

func (d *Daemon) share(room string, ttl time.Duration, noHistory, invite, tree bool) (Share, []string, error) {
	st, err := d.Store.RoomState(room, 1)
	if err != nil {
		return Share{}, nil, err
	}
	room = st.Name // it may be called by its title
	if d.Store.Hosted(room) {
		return Share{}, nil, errors.New("the room is another person's: links to it are theirs to give")
	}
	if ttl <= 0 {
		ttl = defaultShare
	}
	sh := Share{Room: room, Token: rand.Text(), Until: time.Now().Add(ttl).UnixMilli(), Invite: invite, Tree: tree && !invite}
	if noHistory && !invite { // a guest's Crew takes the room's feeds whole
		sh.From = time.Now().UnixMilli()
	}
	if err := d.listenShares(); err != nil { // before the link is kept: one that did not open is none
		return Share{}, nil, err
	}
	d.shareMu.Lock()
	d.shares = append(d.shares, sh)
	err = d.saveShares()
	if err != nil { // one gone with the next restart is none either
		d.shares = d.shares[:len(d.shares)-1]
	}
	d.shareMu.Unlock()
	if err != nil {
		return Share{}, nil, fmt.Errorf("no link: %w", errors.Unwrap(err))
	}
	var urls []string
	hosts := d.hosts()
	if invite {
		return sh, []string{peer.InviteCode(hosts, sh.Room, sh.Token)}, nil
	}
	for _, h := range hosts {
		urls = append(urls, h+"/s/"+sh.Token)
	}
	return sh, urls, nil
}

func (d *Daemon) stopShares(room string, invite bool) (int, error) {
	room = roomOf(d.Store, room)
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	n := 0
	for i := range d.shares {
		if d.shares[i].Room == room && d.shares[i].Invite == invite && d.shares[i].Until > 0 {
			d.shares[i].Until, n = 0, n+1
			delete(d.viewers, d.shares[i].Token)
		}
	}
	return n, d.saveShares()
}

// saw notes a link's tab in sight now, or out of it; tabs gone quiet are dropped, and a link keeps at most 256.
func (d *Daemon) saw(token, tab string, visible bool) {
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	if d.viewers == nil {
		d.viewers = map[string]map[string]int64{}
	}
	tabs, now := d.viewers[token], time.Now().UnixMilli()
	if tabs == nil {
		tabs = map[string]int64{}
		d.viewers[token] = tabs
	}
	for t, at := range tabs {
		if now-at >= seeingFor.Milliseconds() {
			delete(tabs, t)
		}
	}
	if !visible {
		delete(tabs, tab)
	} else if _, ok := tabs[tab]; ok || len(tabs) < 256 {
		tabs[tab] = now
	}
}

// shared finds the live read-only link with this token.
func (d *Daemon) shared(token string) (Share, bool) { return d.link(token, false, false) }

// link finds the live link of a kind with this token; take spends it.
func (d *Daemon) link(token string, invite, take bool) (Share, bool) {
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	now := time.Now().UnixMilli()
	for i, sh := range d.shares {
		if sh.Invite == invite && sh.Until > now && subtle.ConstantTimeCompare([]byte(sh.Token), []byte(token)) == 1 {
			if take {
				d.shares[i].Until = 0
				d.saveShares()
			}
			return sh, true
		}
	}
	return Share{}, false
}

// admitGuest lets another person into a room by an invite, once: they and
// their agent become the room's guests, and their key reaches it here.
func (d *Daemon) admitGuest(token string, g peer.Guest) (Share, error) {
	d.joinMu.Lock() // one join at a time: an invite admits one agent
	defer d.joinMu.Unlock()
	sh, ok := d.link(token, true, false)
	if !ok {
		return sh, status{http.StatusNotFound, errors.New("the invite was used or ran out: ask for a new one")}
	}
	g.Room = sh.Room
	if err := d.Store.Admit(g.Room, g.Name, g.Pub, g.AgentName, g.Agent); err != nil {
		return sh, status{http.StatusConflict, err}
	}
	d.link(token, true, true)
	return sh, d.peers.AddGuest(g)
}

func (d *Daemon) listenShares() error {
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	if d.shareSrv != nil {
		return nil
	}
	addr := platform.Getenv("SHARE_ADDR")
	if addr == "" {
		addr = ":7880"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("share listener %s: %w; free that address, or give the daemon another in CREW_SHARE_ADDR, then crew stop", addr, err)
	}
	d.shareAddr = ln.Addr().String()
	d.shareSrv = &http.Server{Handler: gzipped(sayPanic(d.shareRoutes())), ReadHeaderTimeout: 5 * time.Second}
	go d.shareSrv.Serve(ln)
	log.Printf("shares: serving read-only links on %s", d.shareAddr)
	return nil
}

// shareRoutes serve the page and the reads it needs, for the room of the
// token in the path and nothing else.
func (d *Daemon) shareRoutes() http.Handler {
	s := d.Store
	mux := http.NewServeMux()
	with := func(h func(http.ResponseWriter, *http.Request, Share)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sh, ok := d.shared(r.PathValue("token"))
			if !ok {
				http.Error(w, "This link was stopped or ran out: ask for a new one.", http.StatusNotFound)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			h(w, r, sh)
		}
	}
	mux.HandleFunc("GET /s/{token}", with(func(w http.ResponseWriter, r *http.Request, _ Share) {
		web.ServePage(w, r, http.StatusOK)
	}))
	// Another person's Crew joins by an invite's code, and syncs the room it
	// let them into.
	mux.HandleFunc("POST /i/{token}/join", func(w http.ResponseWriter, r *http.Request) {
		var g peer.Guest
		if err := readJSON(r, &g); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		sh, err := d.admitGuest(r.PathValue("token"), g)
		if err != nil {
			code := http.StatusInternalServerError
			if st, ok := err.(status); ok {
				code = st.code
			}
			writeErr(w, code, err)
			return
		}
		writeJSON(w, map[string]string{"pub": s.OwnerKey(), "name": s.Owner(), "room": sh.Room})
	})
	mux.Handle("/peer/", d.peers.GuestHandler())
	mux.HandleFunc("GET /s/{token}/fonts/{file}", with(func(w http.ResponseWriter, r *http.Request, _ Share) { web.ServeFont(w, r) }))
	// in: the room a read is of. A room link's is its own, whatever the read names; a folder link's the one named,
	// when it is in the folder.
	in := func(r *http.Request, sh Share) (string, bool) {
		name := r.URL.Query().Get("name")
		if !sh.Tree || name == "" || name == sh.Room {
			return sh.Room, true
		}
		return name, s.InFolder(sh.Room, name)
	}
	// roomsOf: the rooms a link lets in now: its room, and with a folder link the rest of the folder.
	roomsOf := func(sh Share) []string {
		if !sh.Tree {
			return []string{sh.Room}
		}
		var out []string
		for _, ri := range s.Rooms() {
			if s.InFolder(sh.Room, ri.Name) {
				out = append(out, ri.Name)
			}
		}
		return out
	}
	mux.HandleFunc("GET /s/{token}/api/whoami", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		writeJSON(w, map[string]any{"name": s.Owner(), "room": sh.Room, "shared": true, "tree": sh.Tree, "ui": web.Rev})
	}))
	// The track its room's card walks, in the plugins' words: what the page draws it with, nothing of this device.
	mux.HandleFunc("GET /s/{token}/api/flow", with(func(w http.ResponseWriter, r *http.Request, _ Share) {
		writeJSON(w, flow.Installed().Guest())
	}))
	// A folder link's rooms, for its list: those of the folder now, none put away.
	mux.HandleFunc("GET /s/{token}/api/rooms", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		if !sh.Tree { // a room link has no list
			http.NotFound(w, r)
			return
		}
		out := []store.RoomInfo{}
		for _, ri := range s.Rooms() {
			if ri.Name == sh.Room || sh.Tree && s.InFolder(sh.Room, ri.Name) {
				ri.Archived, ri.Muted, ri.ForMe = false, false, 0 // the owner's marks, not the guest's
				out = append(out, ri)
			}
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("GET /s/{token}/api/room", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 300
		}
		name, ok := in(r, sh)
		if !ok {
			http.NotFound(w, r)
			return
		}
		st, err := s.RoomState(name, min(limit, 5000)) // as the owner's: its reader scrolls up too
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		d.trimTo(sh, st)
		writeJSON(w, d.reads.since(withNow(d.Dir, st), r.URL.Query()["had"]))
	}))
	// A thread of the link's room, as much of it as the link shows: from its From on.
	mux.HandleFunc("GET /s/{token}/api/thread", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		name, ok := in(r, sh)
		if !ok {
			http.NotFound(w, r)
			return
		}
		vs, err := s.Thread(name, r.URL.Query().Get("id"))
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		vs = slices.DeleteFunc(vs, func(v store.View) bool { return v.TS < sh.From })
		if len(vs) == 0 {
			http.NotFound(w, r)
			return
		}
		unasked(vs)
		writeJSON(w, vs)
	}))
	// A tab of the link says whether it is in sight: picked in its window, not only open.
	mux.HandleFunc("POST /s/{token}/api/seen", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		var q struct {
			Tab     string
			Visible bool
		}
		if readJSON(r, &q) != nil || q.Tab == "" || len(q.Tab) > 64 {
			http.Error(w, "a tab and whether it is in sight", http.StatusBadRequest)
			return
		}
		d.saw(sh.Token, q.Tab, q.Visible)
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /s/{token}/api/watch", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		_, after := filterOf(r, s)
		f := store.Filter{Room: sh.Room, Guest: true, Since: sh.From}
		if sh.Tree {
			f.Room, f.Folder = "", sh.Room
		}
		live := func() bool { _, ok := d.shared(sh.Token); return ok }
		serveWatch(revocable{w, live}, r, s, f, after, nil) // an after of its own replays nothing before the link
	}))
	// Who of the room works now, and how its people show: only the room's own members.
	peopleOf := func(sh Share) (map[string]bool, map[string]fold.Person) {
		here, people := d.membersOf(roomsOf(sh)), fold.LoadPeople(d.Dir)
		maps.DeleteFunc(people, func(n string, _ fold.Person) bool { return !here[n] })
		return here, people
	}
	mux.HandleFunc("GET /s/{token}/api/busy", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		here, people := peopleOf(sh)
		busy, ctx := map[string]int64{}, map[string]agent.ContextUse{}
		for n, until := range d.busy.List() {
			if here[n] {
				busy[n] = until
			}
		}
		for n, c := range d.busy.Contexts() {
			if here[n] {
				ctx[n] = c
			}
		}
		writeJSON(w, map[string]any{"busy": busy, "ctx": ctx, "people": peopleRev(people)})
	}))
	mux.HandleFunc("GET /s/{token}/api/people", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		_, people := peopleOf(sh)
		writeJSON(w, people)
	}))
	mux.HandleFunc("GET /s/{token}/api/blob/{file}", with(func(w http.ResponseWriter, r *http.Request, sh Share) {
		rooms, file := roomsOf(sh), r.PathValue("file")
		if !slices.ContainsFunc(rooms, func(n string) bool { return s.RoomHasBlob(n, file, sh.From) }) && !d.isAvatarIn(rooms, file) {
			http.NotFound(w, r)
			return
		}
		blob.Serve(w, r, d.Dir)
	}))
	return mux
}

// trimTo leaves of a room's state what the link shows: what was said from its From on, the tasks not over by then,
// and of the rooms around this one, by name and topic, those it lets in.
func (d *Daemon) trimTo(sh Share, st *store.RoomState) {
	st.Entries = slices.DeleteFunc(st.Entries, func(v store.View) bool { return v.TS < sh.From })
	unasked(st.Entries)
	st.Asks = slices.DeleteFunc(st.Asks, func(a store.AskView) bool { return a.TS < sh.From })
	st.Pinned = slices.DeleteFunc(st.Pinned, func(p store.PinView) bool { return p.TS < sh.From })
	st.Tasks = slices.DeleteFunc(st.Tasks, func(t store.TaskView) bool { return t.Updated < sh.From && fold.Terminal(t.State) })
	out := func(room string) bool { return !sh.Tree || !d.Store.InFolder(sh.Room, room) }
	st.Path, st.Under = slices.DeleteFunc(st.Path, out), slices.DeleteFunc(st.Under, out)
	maps.DeleteFunc(st.Topics, func(room, _ string) bool { return out(room) })
	if out(st.Up) {
		st.Up = ""
	}
}

// unasked: an answer goes by a link without the words of its question, which may be from before the link; its page
// draws the question it was given.
func unasked(vs []store.View) {
	for i := range vs {
		vs[i].Asked = nil
	}
}

// membersOf: the names in these rooms.
func (d *Daemon) membersOf(rooms []string) map[string]bool {
	out := map[string]bool{}
	for _, room := range rooms {
		if st, err := d.Store.RoomState(room, 1); err == nil {
			for _, m := range st.Members {
				out[m.Name] = true
			}
		}
	}
	return out
}

func (d *Daemon) isAvatarIn(rooms []string, file string) bool {
	for n, p := range fold.LoadPeople(d.Dir) {
		if p.Avatar == file && d.membersOf(rooms)[n] {
			return true
		}
	}
	return false
}

// revocable ends an open stream at its first write after what let its reader
// in is over: a guest's link, a signed-in device's session.
type revocable struct {
	http.ResponseWriter
	live func() bool
}

func (w revocable) Write(b []byte) (int, error) {
	if !w.live() {
		return 0, errors.New("the link or the session is over")
	}
	return w.ResponseWriter.Write(b)
}

func (w revocable) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// hosts: shareHosts, kept half a minute: finding them dials each address, and
// the page asks on every room it opens.
func (d *Daemon) hosts() []string {
	d.shareMu.Lock()
	addr := d.shareAddr
	d.shareMu.Unlock()
	if addr == "" {
		return nil
	}
	d.hostsMu.Lock()
	defer d.hostsMu.Unlock()
	if d.hostsFor != addr || time.Since(d.hostsAt) > 30*time.Second {
		d.hostsList, d.hostsFor, d.hostsAt = shareHosts(addr), addr, time.Now()
	}
	return d.hostsList
}

// shareHosts lists this machine's addresses others may reach the links at.
// An address that does not answer even from here is dropped: a VPN that
// keeps its clients apart gives one that leads nowhere.
func shareHosts(addr string) []string {
	_, port, _ := net.SplitHostPort(addr)
	addrs, _ := net.InterfaceAddrs()
	ok := make([]bool, len(addrs))
	var wg sync.WaitGroup
	for i, a := range addrs {
		if ip, is := a.(*net.IPNet); is && ip.IP.To4() != nil && !ip.IP.IsLoopback() && !ip.IP.IsLinkLocalUnicast() {
			wg.Go(func() {
				if c, err := net.DialTimeout("tcp", net.JoinHostPort(ip.IP.String(), port), 300*time.Millisecond); err == nil {
					c.Close()
					ok[i] = true
				}
			})
		}
	}
	wg.Wait()
	var out []string
	for i, a := range addrs {
		if ok[i] {
			out = append(out, "http://"+net.JoinHostPort(a.(*net.IPNet).IP.String(), port))
		}
	}
	if len(out) == 0 {
		out = append(out, "http://"+strings.Replace(addr, "[::]", "localhost", 1))
	}
	return out
}
