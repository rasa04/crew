package main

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
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type share struct {
	Room   string   `json:"room"`
	Token  string   `json:"token,omitempty"`
	Until  int64    `json:"until"`
	From   int64    `json:"from,omitempty"`   // a link without the history: what came before it stays out
	Invite bool     `json:"invite,omitempty"` // a one-time invite for another person's agent, not a page to read
	URLs   []string `json:"urls,omitempty"`   // in a listing for the page, never stored
	Code   string   `json:"code,omitempty"`   // an invite's code, the same
}

const defaultShare = 8 * time.Hour

func sharesPath(dir string) string { return filepath.Join(dir, "shares.json") }

func (d *daemon) loadShares() error {
	if err := loadJSON(sharesPath(d.store.dir), &d.shares); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.peerMu.Lock()
	guests := len(d.guests)
	d.peerMu.Unlock()
	if len(d.liveShares(false)) > 0 || guests > 0 {
		return d.listenShares()
	}
	return nil
}

// saveShares keeps the live links; d.shareMu is held.
func (d *daemon) saveShares() {
	now := time.Now().UnixMilli()
	live := d.shares[:0]
	for _, sh := range d.shares {
		if sh.Until > now {
			live = append(live, sh)
		}
	}
	d.shares = live
	if err := saveJSON(sharesPath(d.store.dir), d.shares); err != nil {
		log.Printf("shares: %v", err)
	}
}

// liveShares lists the links that still work; with urls only for the page,
// which is the human — tools over the socket see rooms and times.
func (d *daemon) liveShares(urls bool) []share {
	var hosts []string
	if urls {
		hosts = d.hosts() // probes the network: before the lock
	}
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	now, out := time.Now().UnixMilli(), []share{}
	for _, sh := range d.shares {
		if sh.Until > now {
			v := share{Room: sh.Room, Until: sh.Until, From: sh.From, Invite: sh.Invite}
			if sh.Invite && urls {
				v.Code = inviteOf(hosts, sh)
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

func (d *daemon) share(room string, ttl time.Duration, noHistory, invite bool) (share, []string, error) {
	if _, err := d.store.RoomState(room, 1); err != nil {
		return share{}, nil, err
	}
	if d.store.Hosted(room) {
		return share{}, nil, errors.New("the room is another person's: links to it are theirs to give")
	}
	if ttl <= 0 {
		ttl = defaultShare
	}
	sh := share{Room: room, Token: rand.Text(), Until: time.Now().Add(ttl).UnixMilli(), Invite: invite}
	if noHistory && !invite { // a guest's Crew takes the room's feeds whole
		sh.From = time.Now().UnixMilli()
	}
	d.shareMu.Lock()
	d.shares = append(d.shares, sh)
	d.saveShares()
	d.shareMu.Unlock()
	if err := d.listenShares(); err != nil {
		return share{}, nil, err
	}
	var urls []string
	hosts := d.hosts()
	if invite {
		return sh, []string{inviteOf(hosts, sh)}, nil
	}
	for _, h := range hosts {
		urls = append(urls, h+"/s/"+sh.Token)
	}
	return sh, urls, nil
}

func (d *daemon) stopShares(room string, invite bool) int {
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	n := 0
	for i := range d.shares {
		if d.shares[i].Room == room && d.shares[i].Invite == invite && d.shares[i].Until > 0 {
			d.shares[i].Until, n = 0, n+1
		}
	}
	d.saveShares()
	return n
}

// shared finds the live read-only link with this token.
func (d *daemon) shared(token string) (share, bool) { return d.link(token, false, false) }

// link finds the live link of a kind with this token; take spends it.
func (d *daemon) link(token string, invite, take bool) (share, bool) {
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
	return share{}, false
}

// admitGuest lets another person into a room by an invite, once: they and
// their agent become the room's guests, and their key reaches it here.
func (d *daemon) admitGuest(token string, g peerGuest) (share, error) {
	d.joinMu.Lock() // one join at a time: an invite admits one agent
	defer d.joinMu.Unlock()
	sh, ok := d.link(token, true, false)
	if !ok {
		return sh, status{http.StatusNotFound, errors.New("the invite was used or ran out: ask for a new one")}
	}
	g.Room = sh.Room
	if err := d.store.Admit(g.Room, g.Name, g.Pub, g.AgentName, g.Agent); err != nil {
		return sh, status{http.StatusConflict, err}
	}
	d.link(token, true, true)
	return sh, d.editGuests(func(gs []peerGuest) []peerGuest { return append(gs, g) })
}

// editGuests changes the guests in peers.json and here at once.
func (d *daemon) editGuests(f func([]peerGuest) []peerGuest) error {
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	cfg, err := loadPeers(d.store.dir)
	if err != nil {
		return err
	}
	cfg.Guests = f(cfg.Guests)
	if err := savePeers(d.store.dir, cfg); err != nil {
		return err
	}
	d.guests = cfg.Guests
	return nil
}

// dropGuest lets out of a room the guest whose agent or person this is.
func (d *daemon) dropGuest(room, pub string) error {
	return d.editGuests(func(gs []peerGuest) []peerGuest {
		return slices.DeleteFunc(gs, func(g peerGuest) bool { return g.Room == room && (g.Agent == pub || g.Pub == pub) })
	})
}

// invite is what an invite code carries: where this machine answers, the
// room, and the token that is the password to come in by.
type invite struct {
	Addrs []string `json:"a"`
	Room  string   `json:"r"`
	Token string   `json:"t"`
}

const invitePrefix = "CREW1."

var tokenRe = regexp.MustCompile(`^[A-Z2-7]{16,64}$`)

// inviteOf: an invite's code, from the listener's addresses (shareHosts).
func inviteOf(hosts []string, sh share) string {
	c := invite{Room: sh.Room, Token: sh.Token}
	for _, h := range hosts {
		c.Addrs = append(c.Addrs, strings.TrimPrefix(h, "http://"))
	}
	b, _ := json.Marshal(c)
	return invitePrefix + base64.RawURLEncoding.EncodeToString(b)
}

func parseInvite(code string) (invite, error) {
	var c invite
	rest, ok := strings.CutPrefix(strings.TrimSpace(code), invitePrefix)
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if !ok || err != nil || json.Unmarshal(b, &c) != nil || len(c.Addrs) == 0 || !tokenRe.MatchString(c.Token) {
		return c, errors.New("that is not a Crew invite code")
	}
	for _, a := range c.Addrs {
		if _, _, err := net.SplitHostPort(a); err != nil {
			return c, errors.New("that is not a Crew invite code")
		}
	}
	return c, nil
}

// joinByInvite takes this device's agent into another person's room by the
// code they sent: their Crew admits it at the first of its addresses that
// answers, and this one dials theirs there for that room.
func (d *daemon) joinByInvite(code, agent string) (string, error) {
	s := d.store
	c, err := parseInvite(code)
	if err != nil {
		return "", err
	}
	agentPub, err := s.Join(agent)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(peerGuest{Pub: s.owner.pub, Name: s.Owner(), Agent: agentPub, AgentName: agent})
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext}}
	var resp *http.Response
	addr := ""
	for _, a := range c.Addrs { // a network that keeps its clients apart, or one not shared, does not answer: the next may
		if resp, err = hc.Post("http://"+a+"/i/"+c.Token+"/join", "application/json", bytes.NewReader(body)); err == nil {
			addr = a
			break
		}
	}
	if err != nil {
		return "", fmt.Errorf("the inviter's Crew does not answer at %s", strings.Join(c.Addrs, ", "))
	}
	defer resp.Body.Close()
	var out struct{ Pub, Name, Room, Error string }
	json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
	switch {
	case resp.StatusCode != http.StatusOK:
		return "", errors.New(cmp.Or(out.Error, resp.Status))
	case !isHexID(out.Pub, 64) || checkRoomName(out.Room) != nil || out.Room != c.Room:
		return "", errors.New("the inviter's Crew answered with another room")
	}
	pd := peerDial{Addr: addr, Pub: out.Pub, Name: out.Name, Room: out.Room}
	d.peerMu.Lock()
	cfg, err := loadPeers(s.dir)
	if err == nil {
		cfg.Dial = append(slices.DeleteFunc(cfg.Dial, func(x peerDial) bool { return x.Pub == pd.Pub && x.Room == pd.Room }), pd)
		err = savePeers(s.dir, cfg)
	}
	dialed := slices.ContainsFunc(d.peers, func(p *peerState) bool { return p.peerDial == pd })
	d.peerMu.Unlock()
	if err != nil {
		return "", err
	}
	s.Host(out.Room, out.Pub) // before anything of theirs comes: their word on their side counts
	if err := s.Enter(agent, []string{out.Room}); err != nil {
		return "", err
	}
	if !dialed {
		d.dialPeer(pd)
	}
	return out.Room, nil
}

func (d *daemon) listenShares() error {
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	if d.shareSrv != nil {
		return nil
	}
	addr := getenv("SHARE_ADDR")
	if addr == "" {
		addr = ":7880"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("share listener %s: %w", addr, err)
	}
	d.shareAddr = ln.Addr().String()
	d.shareSrv = &http.Server{Handler: d.shareRoutes(), ReadHeaderTimeout: 5 * time.Second}
	go d.shareSrv.Serve(ln)
	log.Printf("shares: serving read-only links on %s", d.shareAddr)
	return nil
}

// shareRoutes serve the page and the reads it needs, for the room of the
// token in the path and nothing else.
func (d *daemon) shareRoutes() http.Handler {
	s := d.store
	mux := http.NewServeMux()
	with := func(h func(http.ResponseWriter, *http.Request, share)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sh, ok := d.shared(r.PathValue("token"))
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			h(w, r, sh)
		}
	}
	mux.HandleFunc("GET /s/{token}", with(func(w http.ResponseWriter, r *http.Request, _ share) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(uiPage)
	}))
	// Another person's Crew joins by an invite's code, and syncs the room it
	// let them into.
	mux.HandleFunc("POST /i/{token}/join", func(w http.ResponseWriter, r *http.Request) {
		var g peerGuest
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
		writeJSON(w, map[string]string{"pub": s.owner.pub, "name": s.Owner(), "room": sh.Room})
	})
	mux.Handle("/peer/", peerAuth(d.peerRoutes(), d.guestScope))
	mux.HandleFunc("GET /s/{token}/fonts/{file}", with(func(w http.ResponseWriter, r *http.Request, _ share) { serveFont(w, r) }))
	mux.HandleFunc("GET /s/{token}/api/whoami", with(func(w http.ResponseWriter, r *http.Request, sh share) {
		writeJSON(w, map[string]any{"name": s.Owner(), "room": sh.Room, "shared": true, "ui": uiRev})
	}))
	mux.HandleFunc("GET /s/{token}/api/room", with(func(w http.ResponseWriter, r *http.Request, sh share) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 1000 {
			limit = 300
		}
		st, err := s.RoomState(sh.Room, limit)
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		st.Entries = slices.DeleteFunc(st.Entries, func(v View) bool { return v.TS < sh.From })
		st.Asks = slices.DeleteFunc(st.Asks, func(a AskView) bool { return a.TS < sh.From })
		writeJSON(w, st)
	}))
	mux.HandleFunc("GET /s/{token}/api/watch", with(func(w http.ResponseWriter, r *http.Request, sh share) {
		_, after := filterOf(r, s)
		serveWatch(revocable{w, d, sh.Token}, r, s, Filter{Room: sh.Room, Guest: true, Since: sh.From}, after, nil) // an after of its own replays nothing before the link
	}))
	// Who of the room works now, and how its people show: only the room's own members.
	mux.HandleFunc("GET /s/{token}/api/busy", with(func(w http.ResponseWriter, r *http.Request, sh share) {
		here := d.membersOf(sh.Room)
		busy, ctx := map[string]int64{}, map[string]contextUse{}
		for n, until := range d.busy.list() {
			if here[n] {
				busy[n] = until
			}
		}
		for n, c := range d.busy.contexts() {
			if here[n] {
				ctx[n] = c
			}
		}
		writeJSON(w, map[string]any{"busy": busy, "ctx": ctx})
	}))
	mux.HandleFunc("GET /s/{token}/api/people", with(func(w http.ResponseWriter, r *http.Request, sh share) {
		writeJSON(w, d.peopleOf(sh.Room))
	}))
	mux.HandleFunc("GET /s/{token}/api/blob/{file}", with(func(w http.ResponseWriter, r *http.Request, sh share) {
		if !s.roomHasBlob(sh.Room, r.PathValue("file"), sh.From) && !d.isAvatarIn(sh.Room, r.PathValue("file")) {
			http.NotFound(w, r)
			return
		}
		serveBlob(w, r, s.dir)
	}))
	return mux
}

// membersOf: the names in a room.
func (d *daemon) membersOf(room string) map[string]bool {
	out := map[string]bool{}
	if st, err := d.store.RoomState(room, 1); err == nil {
		for _, m := range st.Members {
			out[m.Name] = true
		}
	}
	return out
}

// peopleOf: how this device shows the room's members.
func (d *daemon) peopleOf(room string) map[string]person {
	here, out := d.membersOf(room), map[string]person{}
	for n, p := range loadPeople(d.store.dir) {
		if here[n] {
			out[n] = p
		}
	}
	return out
}

func (d *daemon) isAvatarIn(room, file string) bool {
	for _, p := range d.peopleOf(room) {
		if p.Avatar == file {
			return true
		}
	}
	return false
}

// roomHasBlob tells whether an entry of the room, from since on, names the file.
// ponytail: walks the room's log per file; index files by room if rooms grow long.
func (s *Store) roomHasBlob(name, file string, since int64) bool {
	if !blobRe.MatchString(file) {
		return false // no entry names it, and a short name would not narrow the walk
	}
	sha, _, _ := strings.Cut(file, ".")
	s.mu.Lock()
	defer s.mu.Unlock()
	if room := s.room(name); room != nil {
		for _, r := range room.log {
			if r.TS >= since && bytes.Contains(r.raw, []byte(sha)) && slices.Contains(blobsOf(r.raw), file) {
				return true
			}
		}
	}
	return false
}

// revocable ends a guest's open stream at its first write after the link
// was revoked or ran out.
type revocable struct {
	http.ResponseWriter
	d     *daemon
	token string
}

func (w revocable) Write(b []byte) (int, error) {
	if _, ok := w.d.shared(w.token); !ok {
		return 0, errors.New("the link no longer works")
	}
	return w.ResponseWriter.Write(b)
}

func (w revocable) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// hosts: shareHosts, kept half a minute: finding them dials each address, and
// the page asks on every room it opens.
func (d *daemon) hosts() []string {
	d.hostsMu.Lock()
	defer d.hostsMu.Unlock()
	if d.shareAddr == "" {
		return nil
	}
	if d.hostsFor != d.shareAddr || time.Since(d.hostsAt) > 30*time.Second {
		d.hostsList, d.hostsFor, d.hostsAt = shareHosts(d.shareAddr), d.shareAddr, time.Now()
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
