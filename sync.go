package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
)

// Sync between devices. A node may listen for peers; any node may dial peers.
// A laptop behind NAT only dials: one connection carries both directions.
// Requests are signed by the node's human key and accepted only from listed
// keys; every entry is checked against its author's signature and feed chain,
// so a peer can delay or drop entries but never forge them.
//
// Plain HTTP over Tailscale only (onTailnet), which encrypts: one's own
// devices neither dial nor take a peer off it.
// Another person's Crew syncs one room by invite (share.go): a guest the
// listener scopes to it, a dial that carries only it.

const (
	peerBatch   = 1000
	peerSkew    = 2 * time.Minute
	entrySkew   = 10 * time.Minute     // how far ahead an entry from another device may be dated
	maxPeerBody = blob.MaxSize + 1<<20 // a file of the largest size fits one request
)

var listenRetry = 10 * time.Second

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

type peerDial struct {
	Addr string `json:"addr"`
	Pub  string `json:"pub"`
	Name string `json:"name,omitempty"` // what the human calls the device: the page names it when it is down
	Room string `json:"room,omitempty"` // another person's room joined by invite: only it syncs, and they are no device of ours
}

// peerGuest: another person let into one room by invite, with one agent.
type peerGuest struct {
	Pub       string `json:"pub"`
	Name      string `json:"name"`
	Agent     string `json:"agent"`
	AgentName string `json:"agent_name"`
	Room      string `json:"room"`
}

type peerConfig struct {
	Listen string      `json:"listen,omitempty"`
	Allow  []string    `json:"allow,omitempty"`
	Dial   []peerDial  `json:"dial,omitempty"`
	Guests []peerGuest `json:"guests,omitempty"` // served on the share listener, not this one
}

func peersPath(dir string) string { return filepath.Join(dir, "peers.json") }

func loadPeers(dir string) (peerConfig, error) {
	var c peerConfig
	if err := platform.LoadJSON(peersPath(dir), &c); !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	return c, nil
}

func savePeers(dir string, c peerConfig) error { return platform.SaveJSON(peersPath(dir), c) }

// Heads is room id -> author -> last seq.
func (s *Store) Heads() map[string]map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]map[string]uint64{}
	for id, r := range s.rooms {
		m := map[string]uint64{}
		for a, h := range r.feeds {
			if h.Seq > 0 {
				m[a] = h.Seq
			}
		}
		if len(m) > 0 {
			out[id] = m
		}
	}
	return out
}

// FeedAfter returns up to limit stored lines of one author's feed after seq,
// and no more than half a peer request of them: room to spare, an older
// peer's smaller limit included.
func (s *Store) FeedAfter(roomID, author string, after uint64, limit int) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[roomID]
	if room == nil {
		return nil
	}
	var out [][]byte
	size := 0
	recs := room.feeds[author].recs
	for _, r := range recs[min(after, uint64(len(recs))):] {
		if len(out) == limit || size+len(r.Raw) > feedBytes {
			break
		}
		out = append(out, r.Raw)
		size += len(r.Raw) + 1
	}
	return out
}

// feedBytes: the most a batch of entries carries, half a peer request.
var feedBytes = maxPeerBody / 2

// Ingest stores entries that came from a peer. Each must be signed by its
// author and continue that author's feed; duplicates are skipped and anything
// else is refused. via names the peer so its entries are not echoed back.
func (s *Store) Ingest(lines [][]byte, via string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		fresh    []*rec
		firstErr error
		dirty    = map[*Room]bool{}
		written  = map[string]bool{}              // feeds written unsynced: each is synced once, below
		held     map[*Room]map[string]*leaseState // own leases before this batch, in every room: one may lose to another room's
	)
	for _, line := range lines {
		r, err := s.ingestLine(line, via)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if r == nil {
			continue
		}
		fresh = append(fresh, r)
		written[s.feedPath(r.room.ID, r.Author)] = true
		if held == nil {
			held = map[*Room]map[string]*leaseState{}
			for _, room := range s.rooms {
				held[room] = s.ownLeases(room)
			}
		}
		if !s.place(r) {
			dirty[r.room] = true
		}
	}
	// A sync a feed, not one an entry: the lock is held through them, and
	// nothing of the batch is seen before they are done. The order file goes
	// to the disk first, so the feeds' syncs make it durable too.
	if len(written) > 0 {
		platform.Flush(s.order)
	}
	for p := range written {
		if err := journal.SyncPath(p, s.fsync); err != nil {
			log.Printf("feed %s: %v", p, err)
			firstErr = cmp.Or(firstErr, err)
		}
	}
	for room := range dirty {
		s.rebuild(room)
	}
	s.refoldGuests()
	// Entries first: a notice carries the position of the last of them, and a
	// cursor moved past it must not skip the rest of the batch.
	for _, r := range fresh {
		s.publish(r)
	}
	for _, r := range fresh {
		s.released(r)
	}
	s.lostLeases(held)
	return len(fresh), firstErr
}

func (s *Store) ingestLine(line []byte, via string) (*rec, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || len(line) > 4*journal.MaxBody {
		return nil, errors.New("bad line size")
	}
	st, e, err := journal.Decode(line)
	if err != nil {
		return nil, err
	}
	// Room and author become path components: only hex gets that far.
	if e.V != 1 || !journal.IsHexID(e.Room, 32) || !journal.IsHexID(e.Author, 64) || len(e.Body) > journal.MaxBody {
		return nil, errors.New("malformed entry")
	}
	if !st.Signed(e.Author) {
		return nil, fmt.Errorf("bad signature on %s/%s seq %d", e.Room, journal.Short(e.Author), e.Seq)
	}
	sum := sha256.Sum256(st.E)
	id := hex.EncodeToString(sum[:])
	// A clock far ahead would wrap ours or pin a lease for good.
	if e.Lamport > s.lamport+1<<32 {
		return nil, fmt.Errorf("%s/%s seq %d: lamport %d jumps too far", e.Room, journal.Short(e.Author), e.Seq, e.Lamport)
	}
	if e.TS > s.now().Add(entrySkew).UnixMilli() {
		return nil, fmt.Errorf("%s/%s seq %d is dated %s, ahead of this clock", e.Room, journal.Short(e.Author), e.Seq, time.UnixMilli(e.TS).Format(time.DateTime))
	}
	room := s.rooms[e.Room]
	if room == nil {
		if err := os.MkdirAll(filepath.Join(s.dir, "rooms", e.Room), 0o700); err != nil {
			return nil, err
		}
		room = newRoom(e.Room)
		s.rooms[e.Room] = room
	}
	head := room.feeds[e.Author]
	switch {
	case head.Broken:
		return nil, fmt.Errorf("feed %s/%s is damaged", e.Room, journal.Short(e.Author))
	case e.Seq <= head.Seq:
		if e.Seq > 0 && e.Seq <= uint64(len(head.recs)) && head.recs[e.Seq-1].ID != id { // in bounds whatever slips: a daemon that panics syncs nothing
			return nil, fmt.Errorf("feed %s/%s forked at seq %d: was a copy of ~/.crew used on two devices?", e.Room, journal.Short(e.Author), e.Seq)
		}
		return nil, nil
	case e.Seq != head.Seq+1 || e.Prev != head.ID:
		return nil, fmt.Errorf("feed %s/%s: got seq %d after %d, or a fork", e.Room, journal.Short(e.Author), e.Seq, head.Seq)
	}
	return s.commit(room, e, id, append(bytes.Clone(line), '\n'), via, false) // Ingest syncs the feed once a batch
}

// place inserts r into its room's log in (lamport, author) order and applies
// it when it lands at the end; otherwise the room needs a rebuild.
func (s *Store) place(r *rec) bool {
	room := r.room
	i := sort.Search(len(room.log), func(i int) bool { return journal.Before(&r.Entry, &room.log[i].Entry) })
	room.log = slices.Insert(room.log, i, r)
	if i == len(room.log)-1 {
		s.apply(r)
		return true
	}
	return false
}

// rebuild replays a room's log from scratch, so every node with the same
// entries derives the same leases, cards, questions and tasks.
func (s *Store) rebuild(room *Room) {
	fresh := newRoom(room.ID)
	fresh.log, fresh.feeds = room.log, room.feeds
	*room = *fresh // files too: the replay below names them again
	for _, r := range room.log {
		r.to = nil
		s.apply(r)
	}
}

// sign returns the human key's signature, which is this node's identity.
func (s *Store) sign(msg []byte) (pub string, sig []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner.pub, ed25519.Sign(s.owner.key, msg)
}

func requestDigest(method, uri, ts string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(method + "\n" + uri + "\n" + ts + "\n" + hex.EncodeToString(sum[:]))
}

// A peer's signed headers go out as Crew-*, and as Veche-* too, their name
// before, while the peer has not told its build (Crew-Build): one older than
// the rename reads only those. A peer telling its build reads Crew-*, the
// telling shipped after them. ponytail: drop Veche-* once every device tells.
func setHeader(h http.Header, k, v string, veche bool) {
	h.Set("Crew-"+k, v)
	if veche {
		h.Set("Veche-"+k, v)
	}
}

// build: this binary's, told on every request to a peer and in the heads answer.
var build = cmp.Or(platform.Version(), "devel")

func header(h http.Header, k string) string { return cmp.Or(h.Get("Crew-"+k), h.Get("Veche-"+k)) }

func headsDigest(reqSig string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte("heads\n" + reqSig + "\n" + hex.EncodeToString(sum[:]))
}

type peerKey struct{}

// scope is what a guest's requests reach: their rooms, by id, and whose
// entries they may bring: theirs and their agent's. A device has none.
type scope struct {
	rooms   map[string]string // id -> name
	authors map[string]bool
}

type scopeKey struct{}

func scopeOf(r *http.Request) *scope { sc, _ := r.Context().Value(scopeKey{}).(*scope); return sc }

// peerAuth admits requests signed by a key admit knows within the clock
// window, with what the key may reach.
func peerAuth(next http.Handler, admit func(pub string) (*scope, bool)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pubHex := header(r.Header, "Key")
		ts := header(r.Header, "Time")
		sig, _ := hex.DecodeString(header(r.Header, "Sig"))
		ms, _ := strconv.ParseInt(ts, 10, 64)
		pub, _ := hex.DecodeString(pubHex)
		sc, known := admit(pubHex)
		// Key, clock and signature shape first: a stranger's body is never read.
		switch {
		case !known || len(pub) != ed25519.PublicKeySize:
			http.Error(w, "unknown key", http.StatusForbidden)
			return
		case time.Since(time.UnixMilli(ms)).Abs() > peerSkew:
			http.Error(w, "clock skew", http.StatusForbidden)
			return
		case len(sig) != ed25519.SignatureSize:
			http.Error(w, "bad signature", http.StatusForbidden)
			return
		}
		if r.ContentLength > 0 { // only now: a stranger keeps the server's limit
			http.NewResponseController(w).SetReadDeadline(time.Now().Add(readFor(min(r.ContentLength, maxPeerBody))))
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPeerBody))
		switch {
		case err != nil:
			http.Error(w, "body", http.StatusRequestEntityTooLarge)
		case !ed25519.Verify(pub, requestDigest(r.Method, r.URL.RequestURI(), ts, body), sig):
			http.Error(w, "bad signature", http.StatusForbidden)
		default:
			r.Body = io.NopCloser(bytes.NewReader(body))
			ctx := context.WithValue(r.Context(), peerKey{}, pubHex)
			if sc != nil {
				ctx = context.WithValue(ctx, scopeKey{}, sc)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		}
	})
}

func (d *daemon) peerRoutes() *http.ServeMux {
	s := d.store
	mux := http.NewServeMux()
	// The heads answer is signed over the request's own signature, so the
	// dialer knows it reached the key it meant to before pushing anything.
	mux.HandleFunc("GET /peer/heads", func(w http.ResponseWriter, r *http.Request) {
		heads := s.Heads()
		carried := func(string) bool { return true }
		if sc := scopeOf(r); sc != nil {
			maps.DeleteFunc(heads, func(id string, _ map[string]uint64) bool { return sc.rooms[id] == "" })
			carried = func(id string) bool { return sc.rooms[id] != "" }
		}
		out := map[string]any{"pos": s.Pos(), "heads": heads}
		if missing := s.missingFiles(carried); len(missing) > 0 { // files a round failed to bring: the dialer puts those it has
			out["missing"] = missing[:min(len(missing), peerBatch)]
		}
		b, err := json.Marshal(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, sig := s.sign(headsDigest(header(r.Header, "Sig"), b))
		setHeader(w.Header(), "Sig", hex.EncodeToString(sig), r.Header.Get("Crew-Build") == "")
		w.Header().Set("Crew-Build", build)
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	})
	mux.HandleFunc("GET /peer/feed", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
		w.Header().Set("Content-Type", "application/x-ndjson")
		if sc := scopeOf(r); sc != nil && sc.rooms[q.Get("room")] == "" {
			return
		}
		for _, l := range s.FeedAfter(q.Get("room"), q.Get("author"), after, peerBatch) {
			w.Write(l) // a stored line: appending to it would write into the store, under no lock
			w.Write([]byte{'\n'})
		}
	})
	mux.HandleFunc("GET /peer/blob/{file}", func(w http.ResponseWriter, r *http.Request) {
		if f := r.PathValue("file"); blob.Re.MatchString(f) {
			if sc := scopeOf(r); sc != nil && !slices.ContainsFunc(slices.Collect(maps.Values(sc.rooms)), func(room string) bool { return s.roomHasBlob(room, f, 0) }) {
				http.NotFound(w, r)
				return
			}
			http.ServeFile(w, r, blob.Path(s.dir, f))
			return
		}
		http.Error(w, "bad blob name", http.StatusBadRequest)
	})
	mux.HandleFunc("PUT /peer/blob/{file}", func(w http.ResponseWriter, r *http.Request) {
		f := r.PathValue("file")
		if !blob.Re.MatchString(f) {
			http.Error(w, "bad blob name", http.StatusBadRequest)
			return
		}
		sha, ext, _ := strings.Cut(f, ".")
		if _, err := blob.Put(s.dir, "x."+ext, r.Body, sha); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Write([]byte("{}"))
	})
	mux.HandleFunc("POST /peer/push", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		peer := r.Context().Value(peerKey{}).(string)
		lines := bytes.Split(body, []byte{'\n'})
		var err error
		if sc := scopeOf(r); sc != nil { // a guest brings their own and their agent's entries to their room, nothing else
			n := len(lines)
			lines = slices.DeleteFunc(lines, func(l []byte) bool {
				f := journal.FeedOfLine(l)
				return len(bytes.TrimSpace(l)) > 0 && (sc.rooms[f[0]] == "" || !sc.authors[f[1]])
			})
			if len(lines) < n {
				err = errors.New("entries outside the guest's room or not theirs")
			}
		}
		if _, ierr := s.Ingest(lines, peer); ierr != nil {
			err = ierr
		}
		out := map[string]string{}
		if err != nil {
			out["error"] = err.Error()
			log.Printf("peer %s push: %v", journal.Short(peer), err)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /peer/stream", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		peer := r.Context().Value(peerKey{}).(string)
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		backlog, sb := s.Subscribe(Filter{Skip: peer}, after)
		defer s.Unsubscribe(sb)
		sc := scopeOf(r)
		send := func(v View) error {
			if sc != nil { // a guest hears their room while they are still let in
				if sc.rooms[journal.FeedOfLine(v.raw)[0]] == "" {
					return nil
				}
				if _, ok := d.guestScope(peer); !ok {
					return errors.New("the guest was let out")
				}
			}
			_, err := fmt.Fprintf(w, "data: %s\n\n", v.raw)
			return err
		}
		for _, v := range backlog {
			if send(v) != nil {
				return
			}
		}
		ping := time.NewTicker(25 * time.Second)
		defer ping.Stop()
		for {
			if rc.Flush() != nil {
				return
			}
			select {
			case v, ok := <-sb.ch:
				if !ok || send(v) != nil {
					return
				}
			case <-ping.C:
				if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
					return
				}
			case <-r.Context().Done():
				return
			}
		}
	})
	return mux
}

type peerState struct {
	peerDial
	Connected bool   `json:"connected"`
	LastSync  int64  `json:"last_sync,omitempty"`
	Error     string `json:"error,omitempty"`
	Build     string `json:"build,omitempty"` // the peer's, as its heads answer told it
}

type peerClient struct {
	s    *Store
	conf peerDial
	hc   *http.Client
	told atomic.Bool // the peer told its build: it reads Crew-* alone
}

func (p *peerClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+p.conf.Addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	pub, sig := p.s.sign(requestDigest(method, req.URL.RequestURI(), ts, body))
	veche := !p.told.Load()
	setHeader(req.Header, "Key", pub, veche)
	setHeader(req.Header, "Time", ts, veche)
	setHeader(req.Header, "Sig", hex.EncodeToString(sig), veche)
	req.Header.Set("Crew-Build", build)
	resp, err := p.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("%s %s: %s %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

func (p *peerClient) push(ctx context.Context, lines [][]byte) error {
	if len(lines) == 0 {
		return nil
	}
	resp, err := p.do(ctx, http.MethodPost, "/peer/push", bytes.Join(lines, []byte{'\n'}))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct{ Error string }
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	if out.Error != "" {
		return &refused{out.Error}
	}
	return nil
}

// refused is a push the peer took apart from some entries: the connection
// is fine, those entries are not.
type refused struct{ msg string }

func (e *refused) Error() string { return "peer refused: " + e.msg }

// syncOnce catches both sides up, then relays new entries both ways until
// the connection breaks.
func (p *peerClient) syncOnce(ctx context.Context, setState func(func(*peerState))) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := p.s
	// Subscribe first: whatever lands while catching up is relayed after it.
	_, sb := s.Subscribe(Filter{Skip: p.conf.Pub}, s.Pos())
	defer s.Unsubscribe(sb)

	resp, err := p.do(ctx, http.MethodGet, "/peer/heads", nil)
	if err != nil {
		p.told.Store(false) // a peer set back to an old build reads Veche-* again
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPeerBody))
	resp.Body.Close()
	if err != nil {
		return err
	}
	pub, _ := hex.DecodeString(p.conf.Pub)
	sig, _ := hex.DecodeString(header(resp.Header, "Sig"))
	if len(sig) == 0 {
		return errors.New("the peer runs an older crew that does not sign its heads; upgrade it")
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, headsDigest(header(resp.Request.Header, "Sig"), body), sig) {
		return errors.New("the peer at this address does not hold the key it was dialed with")
	}
	theirs := resp.Header.Get("Crew-Build")
	p.told.Store(theirs != "")
	setState(func(st *peerState) { st.Build = theirs })
	var remote struct {
		Pos     uint64
		Heads   map[string]map[string]uint64
		Missing []string // files the peer lacks; an older one never says
	}
	if err := json.Unmarshal(body, &remote); err != nil {
		return err
	}
	// Files a broken-off round left behind get another try.
	p.fetchFiles(ctx, s.missingFiles(p.carriesRoom))
	var feedErr error           // the first feed that would not sync; the rest go on
	bad := map[[2]string]bool{} // feeds that would not sync this round: their live entries are skipped, not retried
	local := s.Heads()
	for room, authors := range remote.Heads {
		if !p.carriesRoom(room) {
			continue
		}
		for author, seq := range authors {
			for have := local[room][author]; have < seq; {
				q := url.Values{"room": {room}, "author": {author}, "after": {strconv.FormatUint(have, 10)}}
				resp, err := p.do(ctx, http.MethodGet, "/peer/feed?"+q.Encode(), nil)
				if err != nil {
					return err
				}
				body, err := io.ReadAll(io.LimitReader(resp.Body, maxPeerBody))
				resp.Body.Close()
				if err != nil {
					return err
				}
				lines := bytes.Split(bytes.TrimSpace(body), []byte{'\n'})
				p.fetchBlobs(ctx, lines) // before the entries, so the page never shows a file that is not here
				if _, err := s.Ingest(lines, p.conf.Pub); err != nil {
					// A bad feed stays behind; the others still sync.
					log.Printf("peer %s: %v", p.conf.Addr, err)
					feedErr = cmp.Or(feedErr, err)
					bad[[2]string{room, author}] = true
				}
				next := s.Heads()[room][author]
				if next == have {
					break // the peer had nothing new after all
				}
				have = next
			}
		}
	}
	// The files the peer lacks, of the rooms this dial carries: after the pull, whose entries name them here too.
	if err := p.sendFiles(ctx, s.namedIn(remote.Missing, p.carriesRoom)); err != nil {
		log.Printf("peer %s: %v", p.conf.Addr, err)
	}
	for room, authors := range s.Heads() {
		if !p.carriesRoom(room) {
			continue
		}
		for author, seq := range authors {
			for theirs := remote.Heads[room][author]; theirs < seq; {
				lines := s.FeedAfter(room, author, theirs, peerBatch)
				if len(lines) == 0 {
					break
				}
				err := p.sendBlobs(ctx, lines) // a file the peer will not take holds back its feed, not the round
				if err == nil {
					if err = p.push(ctx, lines); err != nil && !errors.As(err, new(*refused)) {
						return err
					}
				}
				if err != nil {
					log.Printf("peer %s: %v", p.conf.Addr, err)
					feedErr = cmp.Or(feedErr, err)
					bad[[2]string{room, author}] = true
					break
				}
				theirs += uint64(len(lines)) // a feed's lines run on from seq theirs+1
			}
		}
	}
	setState(func(st *peerState) {
		st.Connected, st.LastSync, st.Error = true, time.Now().UnixMilli(), ""
		if feedErr != nil {
			st.Error = "some feeds lag: " + feedErr.Error()
		}
	})

	errs := make(chan error, 1)
	go func() { errs <- p.stream(ctx, remote.Pos, bad) }()
	var retry <-chan time.Time // feeds left behind (a clock ahead, a full disk) get another round
	if len(bad) > 0 {
		retry = time.After(5 * time.Minute)
	}
	for {
		select {
		case <-retry:
			return fmt.Errorf("another round for feeds that lag: %w", feedErr)
		case v, ok := <-sb.ch:
			if !ok {
				return errors.New("fell behind; resyncing")
			}
			if !bad[journal.FeedOfLine(v.raw)] && p.carries(v.raw) {
				if err := p.sendBlobs(ctx, [][]byte{v.raw}); err != nil {
					return err
				}
				if err := p.push(ctx, [][]byte{v.raw}); err != nil {
					return err // refused too: a feed is out of step, the next round catches it up
				}
				setState(func(st *peerState) { st.LastSync = time.Now().UnixMilli() })
			}
		case err := <-errs:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// stream ingests what the peer relays live. An entry that does not fit ends
// the round so the next one catches its feed up — unless the feed already
// failed this round; then it waits for the next one quietly.
func (p *peerClient) stream(ctx context.Context, after uint64, bad map[[2]string]bool) error {
	resp, err := p.do(ctx, http.MethodGet, "/peer/stream?after="+strconv.FormatUint(after, 10), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4*journal.MaxBody)
	for sc.Scan() {
		if line, ok := bytes.CutPrefix(sc.Bytes(), []byte("data: ")); ok && p.carries(line) {
			line = bytes.Clone(line)
			p.fetchBlobs(ctx, [][]byte{line})
			if _, err := p.s.Ingest([][]byte{line}, p.conf.Pub); err != nil && !bad[journal.FeedOfLine(line)] {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// carriesRoom: a room goes over this connection: any to a device, only the
// invite's to another person.
func (p *peerClient) carriesRoom(id string) bool {
	return p.conf.Room == "" || id == journal.RoomID(p.conf.Room)
}

func (p *peerClient) carries(line []byte) bool { return p.carriesRoom(journal.FeedOfLine(line)[0]) }

// Rooms go between devices over Tailscale only, whose WireGuard encrypts
// them, or within this machine: on a plain network they would go in the
// clear. Entries are signed either way; this keeps them from being read.
var tailnets = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

// onTailnet: whether addr (host:port) is a Tailscale address or this machine's.
func onTailnet(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	return ip.IsLoopback() || slices.ContainsFunc(tailnets, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// dialTailnet refuses a peer whose name resolved off Tailscale.
func dialTailnet(_, address string, _ syscall.RawConn) error {
	if !onTailnet(address) {
		return fmt.Errorf("%s is not on Tailscale: devices sync over Tailscale only", address)
	}
	return nil
}

// onlyTailnet turns away a peer that came over a plain network.
func onlyTailnet(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !onTailnet(r.RemoteAddr) {
			http.Error(w, "devices sync over Tailscale only", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// startPeers opens the peer listener and keeps a connection to every dial peer.
func (d *daemon) startPeers(ctx context.Context) error {
	cfg, err := loadPeers(d.store.dir)
	if err != nil {
		return fmt.Errorf("peers.json: %w", err)
	}
	if cfg.Listen != "" {
		admit := func(k string) (*scope, bool) { return nil, slices.Contains(cfg.Allow, k) }
		d.peerSrv = &http.Server{Handler: onlyTailnet(peerAuth(d.peerRoutes(), admit)), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: peerRead} // a large file gets more (readFor)
		listen := func() error {
			ln, err := net.Listen("tcp", cfg.Listen)
			if err != nil {
				return err
			}
			d.peerAddr = ln.Addr().String()
			go d.peerSrv.Serve(ln)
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
	d.peerMu.Lock()
	d.peerCtx, d.guests = ctx, cfg.Guests
	d.peerMu.Unlock()
	for _, pd := range cfg.Dial {
		d.dialPeer(pd)
	}
	return nil
}

// dialPeer keeps a connection to one peer while the daemon runs.
func (d *daemon) dialPeer(pd peerDial) {
	st := &peerState{peerDial: pd}
	d.peerMu.Lock()
	d.peers = append(d.peers, st)
	ctx := d.peerCtx
	d.peerMu.Unlock()
	set := func(f func(*peerState)) { d.peerMu.Lock(); f(st); d.peerMu.Unlock() }
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 20 * time.Second}
	if pd.Room == "" { // one's own device; a guest's dial goes where the invite says, as it always did
		dialer.Control = dialTailnet
	}
	p := &peerClient{s: d.store, conf: pd, hc: &http.Client{Transport: &http.Transport{
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: 20 * time.Second,
	}}}
	go func() {
		wait := time.Second
		logged := "" // a peer that stays down the same way is logged once; crew peer shows it still
		for ctx.Err() == nil {
			err := p.syncOnce(ctx, set)
			if ctx.Err() != nil {
				return
			}
			set(func(st *peerState) {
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
func (d *daemon) guestScope(pub string) (*scope, bool) {
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	sc := &scope{rooms: map[string]string{}, authors: map[string]bool{}}
	for _, g := range d.guests {
		if g.Pub == pub {
			sc.rooms[journal.RoomID(g.Room)] = g.Room
			sc.authors[g.Pub], sc.authors[g.Agent] = true, true
		}
	}
	return sc, len(sc.rooms) > 0
}

func (d *daemon) peerStates() []peerState {
	d.peerMu.Lock()
	defer d.peerMu.Unlock()
	out := make([]peerState, 0, len(d.peers))
	for _, p := range d.peers {
		out = append(out, *p)
	}
	return out
}

// sendBlobs puts on the peer the blobs these lines name that it lacks.
func (p *peerClient) sendBlobs(ctx context.Context, lines [][]byte) error {
	for _, l := range lines {
		if err := p.sendFiles(ctx, blob.Of(l)); err != nil {
			return err
		}
	}
	return nil
}

// sendFiles puts on the peer those of files it lacks.
func (p *peerClient) sendFiles(ctx context.Context, files []string) error {
	dir := p.s.dir
	for _, b := range files {
		if !blob.Has(dir, b) {
			continue // never reached this device: the peer fetches it elsewhere
		}
		if resp, err := p.do(ctx, http.MethodHead, "/peer/blob/"+b, nil); err == nil {
			resp.Body.Close()
			continue
		}
		data, err := os.ReadFile(blob.Path(dir, b))
		if err != nil {
			return err
		}
		if sum := sha256.Sum256(data); !strings.HasPrefix(b, hex.EncodeToString(sum[:])) {
			os.Remove(blob.Path(dir, b)) // cut short by a crash: fetched again from a device that has it whole
			p.s.mu.Lock()
			p.s.missing[b] = true
			p.s.mu.Unlock()
			continue
		}
		resp, err := p.do(ctx, http.MethodPut, "/peer/blob/"+b, data)
		if err != nil {
			return err
		}
		resp.Body.Close()
	}
	return nil
}

// fetchBlobs gets from the peer the blobs these lines name that this device lacks.
func (p *peerClient) fetchBlobs(ctx context.Context, lines [][]byte) {
	for _, l := range lines {
		p.fetchFiles(ctx, blob.Of(l))
	}
}

// fetchFiles gets from the peer those of files this device lacks.
func (p *peerClient) fetchFiles(ctx context.Context, files []string) {
	dir := p.s.dir
	for _, b := range files {
		if blob.Has(dir, b) {
			continue
		}
		resp, err := p.do(ctx, http.MethodGet, "/peer/blob/"+b, nil)
		if err != nil {
			continue // the peer lacks it too; another may have it
		}
		sha, ext, _ := strings.Cut(b, ".")
		_, err = blob.Put(dir, "x."+ext, resp.Body, sha)
		resp.Body.Close()
		if err != nil {
			log.Printf("peer %s: blob %s: %v", p.conf.Addr, b, err)
		}
	}
}
