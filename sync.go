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
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Sync between devices. A node may listen for peers; any node may dial peers.
// A laptop behind NAT only dials: one connection carries both directions.
// Requests are signed by the node's human key and accepted only from listed
// keys; every entry is checked against its author's signature and feed chain,
// so a peer can delay or drop entries but never forge them.
//
// ponytail: plain HTTP, meant for a tailnet or VPN that already encrypts.
// Over an open network wrap it in TLS pinned to the node key.
// ponytail: all rooms sync to every listed peer — fine for one person's
// devices; teams need per-room membership checks on ingest.

const (
	peerBatch   = 1000
	peerSkew    = 2 * time.Minute
	entrySkew   = 10 * time.Minute // how far ahead an entry from another device may be dated
	maxPeerBody = maxBlob + 1<<20  // a file of the largest size fits one request
)

var listenRetry = 10 * time.Second

type peerDial struct {
	Addr string `json:"addr"`
	Pub  string `json:"pub"`
	Name string `json:"name,omitempty"` // what the human calls the device: the page names it when it is down
}

type peerConfig struct {
	Listen string     `json:"listen,omitempty"`
	Allow  []string   `json:"allow,omitempty"`
	Dial   []peerDial `json:"dial,omitempty"`
}

func peersPath(dir string) string { return filepath.Join(dir, "peers.json") }

func loadPeers(dir string) (peerConfig, error) {
	var c peerConfig
	b, err := os.ReadFile(peersPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(b, &c)
}

func savePeers(dir string, c peerConfig) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(peersPath(dir), append(b, '\n'), 0o600)
}

func isHexID(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Heads is room id -> author -> last seq.
func (s *Store) Heads() map[string]map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]map[string]uint64{}
	for id, r := range s.rooms {
		m := map[string]uint64{}
		for a, h := range r.feeds {
			if h.seq > 0 {
				m[a] = h.seq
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
	// room.log is in lamport order, and an author's lamport grows with its seq.
	for _, r := range room.log {
		if r.Author == author && r.Seq > after {
			if len(out) == limit || size+len(r.raw) > maxPeerBody/2 {
				break
			}
			out = append(out, r.raw)
			size += len(r.raw) + 1
		}
	}
	return out
}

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
		held     map[*Room]map[string]string // own leases before this batch, in every room: one may lose to another room's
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
		if held == nil {
			held = map[*Room]map[string]string{}
			for _, room := range s.rooms {
				held[room] = s.ownLeases(room)
			}
		}
		if !s.place(r) {
			dirty[r.room] = true
		}
	}
	for room := range dirty {
		s.rebuild(room)
	}
	// Entries first: a notice carries the position of the last of them, and a
	// cursor moved past it must not skip the rest of the batch.
	for _, r := range fresh {
		s.publish(r)
	}
	for _, r := range fresh {
		s.released(r)
	}
	// A take from another device that sorts first wins, in this room or
	// another, and the local holder that already went ahead has to hear it.
	// Its lease in another room is released, or it would hold the resource
	// again once the winner lets go.
	now := s.now().UnixMilli()
	for room, own := range held {
		for res, pub := range own {
			l, _ := s.activeLease(res)
			if l == nil || l.holder == pub {
				continue
			}
			s.notice(room.Name, pub, fmt.Sprintf("you lost %s to %s: their lease came first from another device; stop using it", res, s.name(l.holder)), false)
			if mine := leaseIn(room, res, now); mine != nil && mine.holder == pub {
				if _, err := s.append(room, s.idents[s.names[pub]], "lease", leaseBody{Res: res, Op: "release"}); err != nil {
					log.Printf("releasing the lost lease on %s: %v", res, err)
				}
			}
		}
	}
	return len(fresh), firstErr
}

func (s *Store) ingestLine(line []byte, via string) (*rec, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || len(line) > 4*maxBody {
		return nil, errors.New("bad line size")
	}
	var st stored
	if err := json.Unmarshal(line, &st); err != nil {
		return nil, err
	}
	var e Entry
	if err := json.Unmarshal(st.E, &e); err != nil {
		return nil, err
	}
	// Room and author become path components: only hex gets that far.
	if e.V != 1 || !isHexID(e.Room, 32) || !isHexID(e.Author, 64) || len(e.Body) > maxBody {
		return nil, errors.New("malformed entry")
	}
	pub, _ := hex.DecodeString(e.Author)
	sig, err := hex.DecodeString(st.Sig)
	if err != nil || !ed25519.Verify(pub, st.E, sig) {
		return nil, fmt.Errorf("bad signature on %s/%s seq %d", e.Room, short(e.Author), e.Seq)
	}
	sum := sha256.Sum256(st.E)
	id := hex.EncodeToString(sum[:])
	// A clock far ahead would wrap ours or pin a lease for good.
	if e.Lamport > s.lamport+1<<32 {
		return nil, fmt.Errorf("%s/%s seq %d: lamport %d jumps too far", e.Room, short(e.Author), e.Seq, e.Lamport)
	}
	if e.TS > s.now().Add(entrySkew).UnixMilli() {
		return nil, fmt.Errorf("%s/%s seq %d is dated %s, ahead of this clock", e.Room, short(e.Author), e.Seq, time.UnixMilli(e.TS).Format(time.DateTime))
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
	case head.broken:
		return nil, fmt.Errorf("feed %s/%s is damaged", e.Room, short(e.Author))
	case e.Seq <= head.seq:
		for _, r := range room.log {
			if r.Author == e.Author && r.Seq == e.Seq && r.ID != id {
				return nil, fmt.Errorf("feed %s/%s forked at seq %d: was a copy of ~/.veche used on two devices?", e.Room, short(e.Author), e.Seq)
			}
		}
		return nil, nil
	case e.Seq != head.seq+1 || e.Prev != head.id:
		return nil, fmt.Errorf("feed %s/%s: got seq %d after %d, or a fork", e.Room, short(e.Author), e.Seq, head.seq)
	}
	raw := append(bytes.Clone(line), '\n')
	if err := appendLine(filepath.Join(s.dir, "rooms", e.Room, e.Author+".jsonl"), raw); err != nil {
		return nil, err
	}
	r := &rec{Entry: e, ID: id, Pos: uint64(len(s.all)) + 1, room: room, raw: raw[:len(raw)-1], via: via}
	s.lamport = max(s.lamport, e.Lamport)
	s.all = append(s.all, r)
	s.arrived(r)
	room.feeds[e.Author] = feedHead{seq: e.Seq, id: r.ID}
	return r, nil
}

// place inserts r into its room's log in (lamport, author) order and applies
// it when it lands at the end; otherwise the room needs a rebuild.
func (s *Store) place(r *rec) bool {
	room := r.room
	i := sort.Search(len(room.log), func(i int) bool { return before(r, room.log[i]) })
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
	*room = *fresh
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

// feedOfLine names the (room, author) feed a stored line belongs to.
func feedOfLine(line []byte) [2]string {
	var st stored
	var e struct{ Room, Author string }
	if json.Unmarshal(line, &st) == nil {
		json.Unmarshal(st.E, &e)
	}
	return [2]string{e.Room, e.Author}
}

func headsDigest(reqSig string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte("heads\n" + reqSig + "\n" + hex.EncodeToString(sum[:]))
}

type peerKey struct{}

// peerAuth admits requests signed by an allowed key within the clock window.
func peerAuth(next http.Handler, allow []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pubHex := r.Header.Get("Veche-Key")
		ts := r.Header.Get("Veche-Time")
		sig, _ := hex.DecodeString(r.Header.Get("Veche-Sig"))
		ms, _ := strconv.ParseInt(ts, 10, 64)
		pub, _ := hex.DecodeString(pubHex)
		// Key, clock and signature shape first: a stranger's body is never read.
		switch {
		case !slices.Contains(allow, pubHex) || len(pub) != ed25519.PublicKeySize:
			http.Error(w, "unknown key", http.StatusForbidden)
			return
		case time.Since(time.UnixMilli(ms)).Abs() > peerSkew:
			http.Error(w, "clock skew", http.StatusForbidden)
			return
		case len(sig) != ed25519.SignatureSize:
			http.Error(w, "bad signature", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPeerBody))
		switch {
		case err != nil:
			http.Error(w, "body", http.StatusRequestEntityTooLarge)
		case !ed25519.Verify(pub, requestDigest(r.Method, r.URL.RequestURI(), ts, body), sig):
			http.Error(w, "bad signature", http.StatusForbidden)
		default:
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerKey{}, pubHex)))
		}
	})
}

func (d *daemon) peerRoutes() *http.ServeMux {
	s := d.store
	mux := http.NewServeMux()
	// The heads answer is signed over the request's own signature, so the
	// dialer knows it reached the key it meant to before pushing anything.
	mux.HandleFunc("GET /peer/heads", func(w http.ResponseWriter, r *http.Request) {
		b, err := json.Marshal(map[string]any{"pos": s.Pos(), "heads": s.Heads()})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, sig := s.sign(headsDigest(r.Header.Get("Veche-Sig"), b))
		w.Header().Set("Veche-Sig", hex.EncodeToString(sig))
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	})
	mux.HandleFunc("GET /peer/feed", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, l := range s.FeedAfter(q.Get("room"), q.Get("author"), after, peerBatch) {
			w.Write(append(l, '\n'))
		}
	})
	mux.HandleFunc("GET /peer/blob/{file}", func(w http.ResponseWriter, r *http.Request) {
		if f := r.PathValue("file"); blobRe.MatchString(f) {
			http.ServeFile(w, r, blobPath(s.dir, f))
			return
		}
		http.Error(w, "bad blob name", http.StatusBadRequest)
	})
	mux.HandleFunc("PUT /peer/blob/{file}", func(w http.ResponseWriter, r *http.Request) {
		f := r.PathValue("file")
		if !blobRe.MatchString(f) {
			http.Error(w, "bad blob name", http.StatusBadRequest)
			return
		}
		sha, ext, _ := strings.Cut(f, ".")
		if _, err := putBlob(s.dir, "x."+ext, r.Body, sha); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Write([]byte("{}"))
	})
	mux.HandleFunc("POST /peer/push", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n, err := s.Ingest(bytes.Split(body, []byte{'\n'}), r.Context().Value(peerKey{}).(string))
		out := map[string]any{"accepted": n}
		if err != nil {
			out["error"] = err.Error()
			log.Printf("peer %s push: %v", short(r.Context().Value(peerKey{}).(string)), err)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /peer/stream", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		peer := r.Context().Value(peerKey{}).(string)
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		backlog, sb := s.Subscribe(Filter{}, after)
		defer s.Unsubscribe(sb)
		send := func(v View) error {
			if v.via == peer {
				return nil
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
	Addr      string `json:"addr"`
	Name      string `json:"name,omitempty"`
	Pub       string `json:"pub"`
	Connected bool   `json:"connected"`
	LastSync  int64  `json:"last_sync,omitempty"`
	Error     string `json:"error,omitempty"`
}

type peerClient struct {
	d    *daemon
	conf peerDial
	hc   *http.Client
}

func (p *peerClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+p.conf.Addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	pub, sig := p.d.store.sign(requestDigest(method, req.URL.RequestURI(), ts, body))
	req.Header.Set("Veche-Key", pub)
	req.Header.Set("Veche-Time", ts)
	req.Header.Set("Veche-Sig", hex.EncodeToString(sig))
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
	s := p.d.store
	// Subscribe first: whatever lands while catching up is relayed after it.
	_, sb := s.Subscribe(Filter{}, s.Pos())
	defer s.Unsubscribe(sb)

	resp, err := p.do(ctx, http.MethodGet, "/peer/heads", nil)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPeerBody))
	resp.Body.Close()
	if err != nil {
		return err
	}
	pub, _ := hex.DecodeString(p.conf.Pub)
	sig, _ := hex.DecodeString(resp.Header.Get("Veche-Sig"))
	if len(sig) == 0 {
		return errors.New("the peer runs an older veche that does not sign its heads; upgrade it")
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, headsDigest(resp.Request.Header.Get("Veche-Sig"), body), sig) {
		return errors.New("the peer at this address does not hold the key it was dialed with")
	}
	var remote struct {
		Pos   uint64
		Heads map[string]map[string]uint64
	}
	if err := json.Unmarshal(body, &remote); err != nil {
		return err
	}
	// Files a broken-off round left behind get another try.
	p.fetchBlobs(ctx, s.fileLines())
	var feedErr error           // the first feed that would not sync; the rest go on
	bad := map[[2]string]bool{} // feeds that would not sync this round: their live entries are skipped, not retried
	local := s.Heads()
	for room, authors := range remote.Heads {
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
	for room, authors := range s.Heads() {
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

	errs := make(chan error, 2)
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
			if v.via != p.conf.Pub && !bad[feedOfLine(v.raw)] {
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
	sc.Buffer(make([]byte, 64<<10), 4*maxBody)
	for sc.Scan() {
		if line, ok := bytes.CutPrefix(sc.Bytes(), []byte("data: ")); ok {
			line = bytes.Clone(line)
			p.fetchBlobs(ctx, [][]byte{line})
			if _, err := p.d.store.Ingest([][]byte{line}, p.conf.Pub); err != nil && !bad[feedOfLine(line)] {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// startPeers opens the peer listener and keeps a connection to every dial peer.
func (d *daemon) startPeers(ctx context.Context) error {
	cfg, err := loadPeers(d.store.dir)
	if err != nil {
		return fmt.Errorf("peers.json: %w", err)
	}
	if cfg.Listen != "" {
		// ponytail: a file of the largest size arrives within ReadTimeout over
		// ~0.7 Mbit/s; raise it for slower links.
		d.peerSrv = &http.Server{Handler: peerAuth(d.peerRoutes(), cfg.Allow), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Minute}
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
	for _, pd := range cfg.Dial {
		st := &peerState{Addr: pd.Addr, Pub: pd.Pub, Name: pd.Name}
		d.peerMu.Lock()
		d.peers = append(d.peers, st)
		d.peerMu.Unlock()
		set := func(f func(*peerState)) { d.peerMu.Lock(); f(st); d.peerMu.Unlock() }
		p := &peerClient{d: d, conf: pd, hc: &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 20 * time.Second}).DialContext,
			ResponseHeaderTimeout: 20 * time.Second,
		}}}
		go func() {
			wait := time.Second
			logged := "" // a peer that stays down the same way is logged once; veche peer shows it still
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
	return nil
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
