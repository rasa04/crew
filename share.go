package main

// Read-only links to one room, for people who are not your devices: a browser
// page with the room's feed, live, and nothing to write with. They are served
// on a listener of their own on this machine's network addresses, each link
// guarded by a random token; links run out and can be revoked.
//
// ponytail: plain HTTP, like peer sync — on an open Wi-Fi a neighbour could
// read the room; serve it over a tailnet, or add TLS, when that matters.

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type share struct {
	Room  string   `json:"room"`
	Token string   `json:"token,omitempty"`
	Until int64    `json:"until"`
	From  int64    `json:"from,omitempty"` // a link without the history: what came before it stays out
	URLs  []string `json:"urls,omitempty"` // in a listing for the page, never stored
}

const defaultShare = 8 * time.Hour

func sharesPath(dir string) string { return filepath.Join(dir, "shares.json") }

func (d *daemon) loadShares() error {
	if err := loadJSON(sharesPath(d.store.dir), &d.shares); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(d.liveShares(false)) > 0 {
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
		hosts = shareHosts(d.shareAddr) // probes the network: before the lock
	}
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	now, out := time.Now().UnixMilli(), []share{}
	for _, sh := range d.shares {
		if sh.Until > now {
			v := share{Room: sh.Room, Until: sh.Until, From: sh.From}
			for _, h := range hosts {
				v.URLs = append(v.URLs, h+"/s/"+sh.Token)
			}
			out = append(out, v)
		}
	}
	return out
}

func (d *daemon) share(room string, ttl time.Duration, noHistory bool) (share, []string, error) {
	if _, err := d.store.RoomState(room, 1); err != nil {
		return share{}, nil, err
	}
	if ttl <= 0 {
		ttl = defaultShare
	}
	sh := share{Room: room, Token: rand.Text(), Until: time.Now().Add(ttl).UnixMilli()}
	if noHistory {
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
	for _, h := range shareHosts(d.shareAddr) {
		urls = append(urls, h+"/s/"+sh.Token)
	}
	return sh, urls, nil
}

func (d *daemon) stopShares(room string) int {
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	n := 0
	for i := range d.shares {
		if d.shares[i].Room == room && d.shares[i].Until > 0 {
			d.shares[i].Until, n = 0, n+1
		}
	}
	d.saveShares()
	return n
}

// shared finds the live link with this token.
func (d *daemon) shared(token string) (share, bool) {
	d.shareMu.Lock()
	defer d.shareMu.Unlock()
	now := time.Now().UnixMilli()
	for _, sh := range d.shares {
		if sh.Until > now && subtle.ConstantTimeCompare([]byte(sh.Token), []byte(token)) == 1 {
			return sh, true
		}
	}
	return share{}, false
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
