package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/scheme"
	"github.com/rasa04/crew/internal/store"
)

// roomRoutes: rooms as tools and the page read, write and listen to them.
func (d *Daemon) roomRoutes(mux *http.ServeMux) {
	s := d.Store
	mux.HandleFunc("GET /api/rooms", func(w http.ResponseWriter, r *http.Request) {
		if since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64); err == nil { // the page, which has the list already
			writeJSON(w, d.lines.since(s, since))
			return
		}
		writeJSON(w, s.Rooms())
	})
	mux.HandleFunc("GET /api/asks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.OpenAsks(s.Owner()))
	})
	mux.HandleFunc("GET /api/room", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 50
		}
		st, err := s.RoomState(r.URL.Query().Get("name"), min(limit, 5000)) // the page reads further back as its reader scrolls up
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, d.reads.since(withNow(d.Dir, st), r.URL.Query()["had"]))
	})
	mux.HandleFunc("GET /api/thread", func(w http.ResponseWriter, r *http.Request) {
		vs, err := s.Thread(r.URL.Query().Get("name"), r.URL.Query().Get("id"))
		answer(w, http.StatusNotFound, vs, err)
	})
	mux.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
		hits, err := s.Search(r.URL.Query().Get("name"), r.URL.Query().Get("q"), 500)
		answer(w, http.StatusNotFound, hits, err)
	})
	// Files for messages: the page uploads one, then names it in a message.
	mux.HandleFunc("POST /api/blob", func(w http.ResponseWriter, r *http.Request) {
		ref, err := blob.Put(d.Dir, r.URL.Query().Get("name"), r.Body, "")
		answer(w, http.StatusBadRequest, ref, err)
	})
	mux.HandleFunc("GET /api/blob/{file}", func(w http.ResponseWriter, r *http.Request) { blob.Serve(w, r, d.Dir) })
	// A room's card scheme=auto:DIR: the page draws what is found under DIR now.
	mux.HandleFunc("GET /api/scheme", func(w http.ResponseWriter, r *http.Request) {
		home, _ := os.UserHomeDir()
		root, err := scheme.Root(r.URL.Query().Get("root"), home)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, d.scheme(root, home))
	})
	// The human takes an agent or a finished loop out of a room.
	mux.HandleFunc("POST /api/leave", takes(func(r *http.Request, q struct{ Room, Name string }) (any, error) {
		pub := s.PubOf(q.Name)
		q.Room = roomOf(s, q.Room)
		err := s.Leave(q.Room, q.Name)
		// A guest's agent out is the guest let out, one already out too: peers.json may have failed to say so then.
		return map[string]bool{"ok": true}, cmp.Or(err, d.peers.DropGuest(q.Room, pub))
	}))
	mux.HandleFunc("POST /api/post", takes(func(r *http.Request, q struct {
		store.PostReq
		Once string `json:"once"`
	}) (any, error) {
		if fromUI(r) {
			q.As = ""
		}
		v, err := d.posted.once(q.Once, func() (store.View, error) { return s.Post(q.PostReq) })
		if busy := (*fold.BusyError)(nil); errors.As(err, &busy) {
			return nil, status{http.StatusConflict, err}
		}
		return v, err
	}))
	mux.HandleFunc("GET /api/wait", func(w http.ResponseWriter, r *http.Request) {
		f, after := filterOf(r, s)
		if err := mayListen(s, f); err != nil { // a wait answers «nothing new» to a name removed, and to a typo, for good
			answer(w, 0, nil, err)
			return
		}
		timeout := 30 * time.Second
		if t, err := strconv.Atoi(r.URL.Query().Get("timeout")); err == nil && t >= 0 {
			timeout = time.Duration(min(t, 50)) * time.Second
		}
		s.Heard(f, after)
		backlog, sb := s.Subscribe(f, after)
		var unsent []store.View
		defer func() { s.Unsubscribe(sb, unsent...) }()
		if len(backlog) == 0 {
			select {
			case v, ok := <-sb.C:
				if ok {
					backlog = append(backlog, v)
				}
			case <-time.After(timeout):
			case <-r.Context().Done(): // its client gone, or the daemon stopping: nothing new
			}
		}
		writeJSON(w, backlog)
		if http.NewResponseController(w).Flush() != nil {
			unsent = backlog
		} else if f.For != "" && f.Room == "" && r.Context().Err() == nil && !s.Left(f.For) {
			s.Polled(f.For)
		}
	})
	// How far the listeners that say so themselves (Filter.Acks) have handled their events: name → the last one's position.
	mux.HandleFunc("POST /api/heard", local("a name's listener reports it", takes(func(r *http.Request, q map[string]uint64) (any, error) {
		for n, pos := range q {
			if _, err := s.CheckNames([]string{n}); err == nil {
				s.Heard(store.Filter{For: n}, pos)
			}
		}
		return map[string]bool{"ok": true}, nil
	})))
	mux.HandleFunc("GET /api/watch", func(w http.ResponseWriter, r *http.Request) {
		f, after := filterOf(r, s)
		if err := mayListen(s, f); err != nil {
			answer(w, 0, nil, err)
			return
		}
		if h := sessionOf(r); h != "" { // a device signed out, or by a password changed, hears no more
			w = revocable{w, func() bool { return d.auth.live(h) }}
		}
		serveWatch(w, r, s, f, after, func(v store.View) {
			if f.For != "" && f.Room == "" && (v.Kind == "msg" || v.Kind == "ask") && s.KindOf(v.From) == "human" { // the page marks the person's own words alone
				d.busy.Handed(f.For, v.ID, time.Now().UnixMilli())
			}
		})
	})
}

// mayListen: what keeps f's listener from hearing for its name, if anything.
func mayListen(s *store.Store, f store.Filter) error {
	if _, err := s.CheckNames([]string{f.For}); err != nil { // a typo must not listen to nothing
		return status{http.StatusNotFound, err}
	}
	if s.Left(f.For) { // a watch its session left behind ends with it, not on the next reconnect
		return status{http.StatusGone, fmt.Errorf("%s left Crew on this device: join again to get its events", f.For)}
	}
	if f.Session != 0 && s.HeldElsewhere(f.For, f.Session) { // as join: two sessions must not both act on one name's events
		return status{http.StatusConflict, fmt.Errorf("%s is taken by another session on this device", f.For)}
	}
	return nil
}

// posted: what the page wrote lately, by the key it sent with it. A browser whose connection broke before the answer
// sends a POST again by itself, and its person after it: one message, not three. None outlives a restart.
type posted struct {
	mu    sync.Mutex
	views map[string]store.View
	keys  []string // oldest first, to forget the oldest
}

func (p *posted) once(key string, post func() (store.View, error)) (store.View, error) {
	if key == "" {
		return post()
	}
	p.mu.Lock() // the second waits for the first: they are one person's
	defer p.mu.Unlock()
	if v, ok := p.views[key]; ok {
		return v, nil
	}
	v, err := post()
	if err != nil {
		return v, err
	}
	if p.views == nil {
		p.views = map[string]store.View{}
	}
	p.views[key], p.keys = v, append(p.keys, key)
	if len(p.keys) > 200 {
		delete(p.views, p.keys[0])
		p.keys = p.keys[1:]
	}
	return v, nil
}

// roomLines: the rooms as the page's list last had them, and when each came to be so. The page reads the list on every
// event, and one message changes a room or two of a thousand: it is sent those, not 400 KB.
type roomLines struct {
	mu  sync.Mutex
	at  int64 // ms, one more with every reading
	was map[string]roomLine
}

type roomLine struct {
	raw []byte
	at  int64
}

// since: the rooms changed after at, a reading's own word for when it was; all of them for 0 or a word from before a
// restart. n: how many there are, so a page that has more knows one is gone.
func (l *roomLines) since(s *store.Store, at int64) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	if at > l.at {
		at = 0
	}
	l.at = max(time.Now().UnixMilli(), l.at+1)
	now, out := map[string]roomLine{}, []json.RawMessage{}
	for _, ri := range s.Rooms() {
		raw, _ := json.Marshal(ri)
		line, ok := l.was[ri.Name]
		if !ok || !bytes.Equal(line.raw, raw) {
			line = roomLine{raw, l.at}
		}
		if now[ri.Name] = line; line.at > at {
			out = append(out, raw)
		}
	}
	l.was = now
	return map[string]any{"at": l.at, "n": len(now), "rooms": out}
}

// scheme: root's, built at most every ten seconds.
func (d *Daemon) scheme(root, home string) scheme.Scheme {
	d.schemeMu.Lock()
	defer d.schemeMu.Unlock()
	if d.schemeRoot == root && time.Since(d.schemeAt) < 10*time.Second {
		return d.schemeOut
	}
	s := d.Store
	l := scheme.Live{Dir: d.Dir, Roles: map[string]string{}, Known: s.Known, States: d.peers.States(), UIAddr: d.uiAddr}
	for n, p := range fold.LoadPeople(d.Dir) {
		if p.Role != "" {
			l.Roles[n] = p.Role
		}
	}
	for _, ri := range s.Rooms() {
		if ri.Archived || ri.Responsible == "" {
			continue
		}
		if ri.Step == "" {
			continue
		}
		m := []string{ri.Responsible}
		if st, err := s.RoomState(ri.Name, 1); err == nil {
			for _, mv := range st.Members {
				m = append(m, mv.Name)
			}
		}
		l.Pipeline = append(l.Pipeline, m)
	}
	l.Peers, _ = peer.LoadConfig(d.Dir)
	d.schemeRoot, d.schemeAt, d.schemeOut = root, time.Now(), scheme.Build(root, home, l)
	return d.schemeOut
}

// withNow adds to a room's tasks where what their loops watch stands, as
// each loop's watcher keeps it (loop.NowPath): every run of a loop is a task,
// and only those shown read a file.
func withNow(dir string, st *store.RoomState) *store.RoomState {
	for i, t := range st.Tasks {
		if fold.NameRe.MatchString(t.From) { // checked before it becomes a path: names come from other devices too
			b, _ := os.ReadFile(loop.NowPath(dir, t.From))
			st.Tasks[i].Now = string(b)
		}
	}
	return st
}

// roomOf: the name of the room people call name, which may be its title: links, guests and listeners are kept by it.
func roomOf(s *store.Store, name string) string {
	if st, err := s.RoomState(name, 0); err == nil {
		return st.Name
	}
	return name
}

// filterOf reads for/room/after; no after (or Last-Event-ID) means "from now".
func filterOf(r *http.Request, s *store.Store) (store.Filter, uint64) {
	q := r.URL.Query()
	after := s.Pos()
	a := q.Get("after")
	if a == "" {
		a = r.Header.Get("Last-Event-ID")
	}
	if n, err := strconv.ParseUint(a, 10, 64); err == nil {
		after = n
	}
	session, _ := strconv.Atoi(q.Get("session"))
	return store.Filter{For: q.Get("for"), Room: roomOf(s, q.Get("room")), Closes: q.Get("closes") == "1", Session: session, Acks: q.Get("acks") == "1"}, after
}

// serveWatch streams what matches f as server-sent events until the client
// goes, telling sent (if any) of each event it got out.
var pingEvery = 25 * time.Second // the page opens anew a stream silent for a minute (ui.html, alive)

func serveWatch(w http.ResponseWriter, r *http.Request, s *store.Store, f store.Filter, after uint64, sent func(store.View)) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	backlog, sb := s.Subscribe(f, after)
	var unsent []store.View
	defer func() { s.Unsubscribe(sb, unsent...) }()
	from := after
	if f.Acks { // after is what was sent, not heard: it starts only a name with no cursor
		from = min(after, s.Resume(f.For))
	}
	s.Heard(f, from)
	// Noted once it caught up, not at each entry: the note waits its turn behind every writer and its disk, and under
	// six of them a listener fell seconds behind.
	var at uint64
	note := func() {
		if at > 0 && !f.Acks {
			s.Heard(f, at)
			at = 0
		}
	}
	defer note()
	send := func(v store.View) error {
		if f.Guest {
			v.Asked = nil // as unasked
			if fold.Service(v.Kind) {
				v.Body = json.RawMessage(`{}`)
			}
		}
		b, _ := json.Marshal(v)
		_, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", v.Pos, b)
		if err == nil { // one written to a connection already gone fails here, not above: it was not heard
			err = rc.Flush()
		}
		if err == nil && v.Kind != "notice" {
			at = v.Pos
		}
		if err == nil && sent != nil {
			sent(v)
		}
		return err
	}
	for i, v := range backlog {
		if send(v) != nil {
			unsent = backlog[i:]
			return
		}
	}
	note()
	if _, err := io.WriteString(w, ": ok\n\n"); err != nil || rc.Flush() != nil {
		return
	}
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		select {
		case v, ok := <-sb.C:
			if !ok {
				return
			}
			if send(v) != nil {
				unsent = []store.View{v}
				return
			}
			if len(sb.C) == 0 {
				note()
			}
		case <-ping.C:
			if _, err := io.WriteString(w, "event: ping\ndata:\n\n"); err != nil || rc.Flush() != nil { // the page counts on it; crew watch reads "data: " alone
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}
