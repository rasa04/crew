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
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

const (
	peerBatch = 1000
	peerSkew  = 2 * time.Minute
)

var listenRetry = 10 * time.Second

// peopleEvery: how often a device trades people.json with one it dials.
var peopleEvery = time.Minute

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

// Dial: a peer this device dials, in peers.json.
type Dial struct {
	Addr string `json:"addr"`
	Pub  string `json:"pub"`
	Name string `json:"name,omitempty"` // what the human calls the device: the page names it when it is down
	Room string `json:"room,omitempty"` // another person's room joined by invite: only it syncs, and they are no device of ours
}

// Guest: another person let into one room by invite, with one agent.
type Guest struct {
	Pub       string `json:"pub"`
	Name      string `json:"name"`
	Agent     string `json:"agent"`
	AgentName string `json:"agent_name"`
	Room      string `json:"room"`
}

// Config is peers.json: where this device listens for its other devices
// and their keys, the peers it dials, and its guests.
type Config struct {
	Listen string   `json:"listen,omitempty"`
	Allow  []string `json:"allow,omitempty"`
	Dial   []Dial   `json:"dial,omitempty"`
	Guests []Guest  `json:"guests,omitempty"` // served on the share listener, not this one
}

func peersPath(dir string) string { return filepath.Join(dir, "peers.json") }

// LoadConfig reads peers.json; none is an empty config.
func LoadConfig(dir string) (Config, error) {
	var c Config
	if err := platform.LoadJSON(peersPath(dir), &c); !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	return c, nil
}

// SaveConfig writes peers.json; the daemon reads it as it starts.
func SaveConfig(dir string, c Config) error { return platform.SaveJSON(peersPath(dir), c) }

// Trust: what the config says of other keys, for the store: the person's
// other devices, and whose rooms this device joined by invite.
func (c Config) Trust() store.Trust {
	t := store.Trust{Devices: slices.Clone(c.Allow), Hosts: map[string]string{}}
	for _, p := range c.Dial {
		if p.Room != "" { // another person's, for one room
			t.Hosts[p.Room] = p.Pub
			continue
		}
		t.Devices = append(t.Devices, p.Pub)
	}
	return t
}

func requestDigest(method, uri, ts string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(method + "\n" + uri + "\n" + ts + "\n" + hex.EncodeToString(sum[:]))
}

// build: this binary's, told on every request to a peer and in the heads answer.
var build = cmp.Or(platform.Version(), "devel")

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
		pubHex := r.Header.Get("Crew-Key")
		ts := r.Header.Get("Crew-Time")
		sig, _ := hex.DecodeString(r.Header.Get("Crew-Sig"))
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
			http.NewResponseController(w).SetReadDeadline(time.Now().Add(readFor(min(r.ContentLength, store.MaxPeerBody))))
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, store.MaxPeerBody))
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

func (n *Node) routes() *http.ServeMux {
	s := n.s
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
		if missing := s.MissingFiles(carried); len(missing) > 0 { // files a round failed to bring: the dialer puts those it has
			out["missing"] = missing[:min(len(missing), peerBatch)]
		}
		b, err := json.Marshal(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n.answer(w, r, b)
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
			if sc := scopeOf(r); sc != nil && !slices.ContainsFunc(slices.Collect(maps.Values(sc.rooms)), func(room string) bool { return s.RoomHasBlob(room, f, 0) }) {
				http.NotFound(w, r)
				return
			}
			http.ServeFile(w, r, blob.Path(n.dir, f))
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
		if _, err := blob.Put(n.dir, "x."+ext, r.Body, sha); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Write([]byte("{}"))
	})
	// A device of this person's trades people.json and the versions of
	// rights: this one takes its newer records and the versions it lacks, and
	// answers with its own and the pictures it lacks.
	mux.HandleFunc("POST /peer/people", func(w http.ResponseWriter, r *http.Request) {
		if scopeOf(r) != nil { // another person's Crew: how this one shows people, and its rights, stay here
			http.Error(w, "people go between one's own devices", http.StatusForbidden)
			return
		}
		var theirs struct {
			People map[string]fold.Person
			Rights []fold.RightsVersion
		}
		if err := json.NewDecoder(r.Body).Decode(&theirs); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m, err := fold.MergePeople(n.dir, theirs.People)
		if err == nil {
			err = s.MergeRights(theirs.Rights)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var missing []string
		for _, p := range m {
			if p.Avatar != "" && !blob.Has(n.dir, p.Avatar) {
				missing = append(missing, p.Avatar)
			}
		}
		b, _ := json.Marshal(map[string]any{"people": m, "missing": missing, "rights": fold.RightsVersions(n.dir)})
		n.answer(w, r, b)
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
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /peer/stream", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		peer := r.Context().Value(peerKey{}).(string)
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		backlog, sb := s.Subscribe(store.Filter{Skip: peer}, after)
		defer s.Unsubscribe(sb)
		sc := scopeOf(r)
		send := func(v store.View) error {
			if sc != nil { // a guest hears their room while they are still let in
				if sc.rooms[journal.FeedOfLine(v.Raw)[0]] == "" {
					return nil
				}
				if _, ok := n.guestScope(peer); !ok {
					return errors.New("the guest was let out")
				}
			}
			_, err := fmt.Fprintf(w, "data: %s\n\n", v.Raw)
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
			case v, ok := <-sb.C:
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

// answer writes b signed over the request's own signature (signed checks it).
func (n *Node) answer(w http.ResponseWriter, r *http.Request, b []byte) {
	_, sig := n.s.Sign(headsDigest(r.Header.Get("Crew-Sig"), b))
	w.Header().Set("Crew-Sig", hex.EncodeToString(sig))
	w.Header().Set("Crew-Build", build)
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// State: a dial and how it stands, as crew peer and the page show it.
type State struct {
	Dial
	Connected bool   `json:"connected"`
	LastSync  int64  `json:"last_sync,omitempty"`
	Error     string `json:"error,omitempty"`
	Build     string `json:"build,omitempty"` // the peer's, as its heads answer told it
}

type peerClient struct {
	s    *store.Store
	dir  string
	conf Dial
	hc   *http.Client
}

func (p *peerClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+p.conf.Addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	pub, sig := p.s.Sign(requestDigest(method, req.URL.RequestURI(), ts, body))
	req.Header.Set("Crew-Key", pub)
	req.Header.Set("Crew-Time", ts)
	req.Header.Set("Crew-Sig", hex.EncodeToString(sig))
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
func (p *peerClient) syncOnce(ctx context.Context, setState func(func(*State))) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := p.s
	// Subscribe first: whatever lands while catching up is relayed after it.
	_, sb := s.Subscribe(store.Filter{Skip: p.conf.Pub}, s.Pos())
	defer s.Unsubscribe(sb)

	resp, err := p.do(ctx, http.MethodGet, "/peer/heads", nil)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, store.MaxPeerBody))
	resp.Body.Close()
	if err != nil {
		return err
	}
	if err := p.signed(resp, body); err != nil {
		return err
	}
	theirs := resp.Header.Get("Crew-Build")
	setState(func(st *State) { st.Build = theirs })
	var remote struct {
		Pos     uint64
		Heads   map[string]map[string]uint64
		Missing []string // files the peer lacks; an older one never says
	}
	if err := json.Unmarshal(body, &remote); err != nil {
		return err
	}
	// Files a broken-off round left behind get another try.
	p.fetchFiles(ctx, s.MissingFiles(p.carriesRoom))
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
				body, err := io.ReadAll(io.LimitReader(resp.Body, store.MaxPeerBody))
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
	if err := p.sendFiles(ctx, s.NamedIn(remote.Missing, p.carriesRoom)); err != nil {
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
	setState(func(st *State) {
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
	var people <-chan time.Time // traded now and every peopleEvery, with one's own devices only
	if p.conf.Room == "" {
		people = time.After(0)
	}
	logged := "" // a trade that fails the same way, an older peer's, is logged once
	for {
		select {
		case <-retry:
			return fmt.Errorf("another round for feeds that lag: %w", feedErr)
		case <-people:
			people = time.After(peopleEvery)
			if err := p.people(ctx); err != nil && ctx.Err() == nil && err.Error() != logged {
				logged = err.Error()
				log.Printf("peer %s: people: %v", p.conf.Addr, err)
			}
		case v, ok := <-sb.C:
			if !ok {
				return errors.New("fell behind; resyncing")
			}
			if !bad[journal.FeedOfLine(v.Raw)] && p.carries(v.Raw) {
				if err := p.sendBlobs(ctx, [][]byte{v.Raw}); err != nil {
					return err
				}
				if err := p.push(ctx, [][]byte{v.Raw}); err != nil {
					return err // refused too: a feed is out of step, the next round catches it up
				}
				setState(func(st *State) { st.LastSync = time.Now().UnixMilli() })
			}
		case err := <-errs:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// people trades people.json and the versions of rights with a device of
// this person's: each takes the other's newer records and the versions it
// lacks, and the pictures the records name follow, fetched before the records
// as files are before their entries.
func (p *peerClient) people(ctx context.Context) error {
	b, _ := json.Marshal(map[string]any{"people": fold.LoadPeople(p.dir), "rights": fold.RightsVersions(p.dir)})
	resp, err := p.do(ctx, http.MethodPost, "/peer/people", b)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, store.MaxPeerBody))
	resp.Body.Close()
	if err != nil {
		return err
	}
	if err := p.signed(resp, body); err != nil {
		return err
	}
	var out struct {
		People  map[string]fold.Person
		Missing []string // pictures the peer lacks
		Rights  []fold.RightsVersion
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return err
	}
	var pics []string
	for _, q := range out.People {
		pics = append(pics, q.Avatar)
	}
	p.fetchFiles(ctx, pics)
	if _, err := fold.MergePeople(p.dir, out.People); err != nil {
		return err
	}
	if err := p.s.MergeRights(out.Rights); err != nil {
		return err
	}
	return p.sendFiles(ctx, out.Missing)
}

// signed checks an answer came from the key this dial meant to reach.
func (p *peerClient) signed(resp *http.Response, body []byte) error {
	pub, _ := hex.DecodeString(p.conf.Pub)
	sig, _ := hex.DecodeString(resp.Header.Get("Crew-Sig"))
	if len(sig) == 0 {
		return errors.New("the peer runs an older crew that does not sign its heads; upgrade it")
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, headsDigest(resp.Request.Header.Get("Crew-Sig"), body), sig) {
		return errors.New("the peer at this address does not hold the key it was dialed with")
	}
	return nil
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

// OnTailnet: whether addr (host:port) is a Tailscale address or this machine's.
func OnTailnet(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	return ip.IsLoopback() || tailscale(ip)
}

func tailscale(ip netip.Addr) bool {
	return slices.ContainsFunc(tailnets, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// tailnetIPs: this machine's Tailscale addresses, IPv4 first.
func tailnetIPs() []netip.Addr {
	addrs, _ := net.InterfaceAddrs()
	var out []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && tailscale(p.Addr().Unmap()) {
			out = append(out, p.Addr().Unmap())
		}
	}
	slices.SortStableFunc(out, func(a, b netip.Addr) int { return cmp.Compare(a.BitLen(), b.BitLen()) })
	return out
}

// dialTailnet refuses a peer whose name resolved off Tailscale.
func dialTailnet(_, address string, _ syscall.RawConn) error {
	if !OnTailnet(address) {
		return fmt.Errorf("%s is not on Tailscale: devices sync over Tailscale only", address)
	}
	return nil
}

// onlyTailnet turns away a peer that came over a plain network.
func onlyTailnet(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !OnTailnet(r.RemoteAddr) {
			http.Error(w, "devices sync over Tailscale only", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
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
	peers   []*State
	ctx     context.Context
	guests  []Guest              // other people let into a room by invite, served on the share listener
	allow   []string             // the keys of this person's other devices the listener takes
	invites map[string]time.Time // a device's invite token -> when it runs out; a restart drops them
	now     func() time.Time
}

// New gives the node of the store at dir; Start starts it.
func New(s *store.Store, dir string) *Node {
	return &Node{s: s, dir: dir, invites: map[string]time.Time{}, now: time.Now}
}

// Start opens the peer listener and keeps a connection to every dial peer
// until ctx is done.
func (n *Node) Start(ctx context.Context) error {
	cfg, err := LoadConfig(n.dir)
	if err != nil {
		return fmt.Errorf("peers.json: %w", err)
	}
	n.mu.Lock()
	n.ctx, n.guests, n.allow = ctx, cfg.Guests, cfg.Allow
	n.mu.Unlock()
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
			if err != nil {
				return err
			}
			n.mu.Lock()
			n.Addr = ln.Addr().String()
			n.mu.Unlock()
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

// Close closes the listener.
func (n *Node) Close() {
	if n.srv != nil {
		n.srv.Close()
	}
}

// dial keeps a connection to one peer while the daemon runs.
func (n *Node) dial(pd Dial) {
	st := &State{Dial: pd}
	n.mu.Lock()
	n.peers = append(n.peers, st)
	ctx := n.ctx
	n.mu.Unlock()
	set := func(f func(*State)) { n.mu.Lock(); f(st); n.mu.Unlock() }
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 20 * time.Second}
	if pd.Room == "" { // one's own device; a guest's dial goes where the invite says, as it always did
		dialer.Control = dialTailnet
	}
	p := &peerClient{s: n.s, dir: n.dir, conf: pd, hc: &http.Client{Transport: &http.Transport{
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
func (n *Node) GuestHandler() http.Handler { return peerAuth(n.routes(), n.guestScope) }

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

// DropGuest lets out of a room the guest whose agent or person this is.
func (n *Node) DropGuest(room, pub string) error {
	_, err := n.edit(func(c *Config) {
		c.Guests = slices.DeleteFunc(c.Guests, func(g Guest) bool { return g.Room == room && (g.Agent == pub || g.Pub == pub) })
	})
	return err
}

// Invite is what an invite code carries: where this machine answers, the
// room, and the token that is the password to come in by. A device's code
// carries the inviting device's key instead of a room.
type Invite struct {
	Addrs []string `json:"a"`
	Room  string   `json:"r,omitempty"`
	Pub   string   `json:"k,omitempty"`
	Token string   `json:"t"`
}

const (
	invitePrefix = "CREW1."
	devicePrefix = "CREWDEV1."
)

var tokenRe = regexp.MustCompile(`^[A-Z2-7]{16,64}$`)

// InviteCode: an invite's code, from the share listener's addresses
// (shareHosts).
func InviteCode(hosts []string, room, token string) string {
	c := Invite{Room: room, Token: token}
	for _, h := range hosts {
		c.Addrs = append(c.Addrs, strings.TrimPrefix(h, "http://"))
	}
	return encode(invitePrefix, c)
}

func encode(prefix string, c Invite) string {
	b, _ := json.Marshal(c)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseInvite reads an invite's code.
func ParseInvite(code string) (Invite, error) {
	c, ok := decode(invitePrefix, code)
	if !ok {
		return c, errors.New("that is not a Crew invite code")
	}
	return c, nil
}

func decode(prefix, code string) (Invite, bool) {
	var c Invite
	rest, ok := strings.CutPrefix(strings.TrimSpace(code), prefix)
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if !ok || err != nil || json.Unmarshal(b, &c) != nil || len(c.Addrs) == 0 || !tokenRe.MatchString(c.Token) {
		return c, false
	}
	for _, a := range c.Addrs {
		if _, _, err := net.SplitHostPort(a); err != nil {
			return c, false
		}
	}
	return c, true
}

// JoinByInvite takes this device's agent into another person's room by the
// code they sent: their Crew admits it at the first of its addresses that
// answers, and this one dials theirs there for that room.
func (n *Node) JoinByInvite(code, agent string) (string, error) {
	s := n.s
	c, err := ParseInvite(code)
	if err != nil {
		return "", err
	}
	agentPub, err := s.Join(agent)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(Guest{Pub: s.OwnerKey(), Name: s.Owner(), Agent: agentPub, AgentName: agent})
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
	case !journal.IsHexID(out.Pub, 64) || fold.CheckName(out.Room) != nil || out.Room != c.Room:
		return "", errors.New("the inviter's Crew answered with another room")
	}
	pd := Dial{Addr: addr, Pub: out.Pub, Name: out.Name, Room: out.Room}
	n.mu.Lock()
	cfg, err := LoadConfig(n.dir)
	if err == nil {
		cfg.Dial = append(slices.DeleteFunc(cfg.Dial, func(x Dial) bool { return x.Pub == pd.Pub && x.Room == pd.Room }), pd)
		err = SaveConfig(n.dir, cfg)
	}
	dialed := slices.ContainsFunc(n.peers, func(p *State) bool { return p.Dial == pd })
	n.mu.Unlock()
	if err != nil {
		return "", err
	}
	s.Host(out.Room, out.Pub) // before anything of theirs comes: their word on their side counts
	if err := s.Enter(agent, []string{out.Room}); err != nil {
		return "", err
	}
	if !dialed {
		n.dial(pd)
	}
	return out.Room, nil
}

// deviceTTL: how long a device's invite code works.
const deviceTTL = 15 * time.Minute

// InviteDevice gives a code another device of this person's joins by, once
// within deviceTTL: where this one listens on the tailnet, its key and a token.
func (n *Node) InviteDevice() (string, error) {
	ips := tailnetIPs()
	if n.srv == nil {
		ip := "<this device's tailnet IP>"
		if len(ips) > 0 {
			ip = ips[0].String()
		}
		return "", fmt.Errorf("this device does not listen for its devices: run crew peer listen %s first", net.JoinHostPort(ip, "7879"))
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	host, port, err := net.SplitHostPort(n.Addr)
	if err != nil {
		return "", errors.New("the peer listener is not up yet: crew.log says why")
	}
	var addrs []string
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsUnspecified() { // it listens on all: its tailnet addresses
		for _, ip := range ips {
			addrs = append(addrs, net.JoinHostPort(ip.String(), port))
		}
	} else if OnTailnet(n.Addr) {
		addrs = []string{n.Addr}
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("%s is no tailnet address: devices sync over Tailscale only", n.Addr)
	}
	maps.DeleteFunc(n.invites, func(_ string, until time.Time) bool { return n.now().After(until) })
	token := rand.Text()
	n.invites[token] = n.now().Add(deviceTTL)
	return encode(devicePrefix, Invite{Addrs: addrs, Pub: n.s.OwnerKey(), Token: token}), nil
}

// invited: whether a device's invite token works; take spends it.
func (n *Node) invited(token string, take bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	until, ok := n.invites[token]
	ok = ok && !n.now().After(until)
	if take || !ok {
		delete(n.invites, token)
	}
	return ok
}

// join takes another device of this person's in by its invite's token: the
// token is the password, the request's signature proves the device's key.
// It answers with this device's name and the keys of its person's others.
// ponytail: those others do not learn the new device: it joins each of them
// too, until device keys are certified by their person's (BACKLOG, several
// people in one Crew).
func (n *Node) join(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	gone := func(w http.ResponseWriter) {
		http.Error(w, "the code was used or ran out: run crew peer invite there again", http.StatusNotFound)
	}
	if !n.invited(token, false) { // a stranger's body is never read
		gone(w)
		return
	}
	peerAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pub := r.Context().Value(peerKey{}).(string)
		if !n.invited(token, true) {
			gone(w)
			return
		}
		cfg, err := n.edit(func(c *Config) {
			if !slices.Contains(c.Allow, pub) {
				c.Allow = append(c.Allow, pub)
			}
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n.s.AddDevice(pub)
		name, _ := os.Hostname()
		name, _, _ = strings.Cut(name, ".")
		b, _ := json.Marshal(map[string]any{"name": name, "devices": slices.DeleteFunc(cfg.Trust().Devices, func(k string) bool { return k == pub })})
		n.answer(w, r, b)
	}), func(string) (*scope, bool) { return nil, true }).ServeHTTP(w, r)
}

// JoinDevice takes this device in as another of its person's by the code a
// device of theirs gave: that device answers at one of the code's addresses,
// signed by the code's key, and peers.json gets a dial to it and its
// person's other devices as this one's; a restart applies it.
func (n *Node) JoinDevice(code string) (Dial, error) {
	c, ok := decode(devicePrefix, code)
	if !ok || !journal.IsHexID(c.Pub, 64) {
		return Dial{}, errors.New("that is not a device's code: crew peer invite on the device gives one")
	}
	own := n.s.OwnerKey()
	if c.Pub == own {
		return Dial{}, errors.New("that is this device's own code")
	}
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: (&net.Dialer{Timeout: 3 * time.Second, Control: dialTailnet}).DialContext,
	}}
	var err error
	for _, a := range c.Addrs {
		p := &peerClient{s: n.s, conf: Dial{Addr: a, Pub: c.Pub}, hc: hc}
		var resp *http.Response
		if resp, err = p.do(context.Background(), http.MethodPost, "/peer/join/"+c.Token, nil); err != nil {
			continue // another address of the device may answer
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if err := p.signed(resp, body); err != nil {
			return Dial{}, err
		}
		var out struct {
			Name    string
			Devices []string
		}
		json.Unmarshal(body, &out)
		pd := Dial{Addr: a, Pub: c.Pub, Name: out.Name}
		_, err := n.edit(func(cfg *Config) {
			cfg.Dial = append(slices.DeleteFunc(cfg.Dial, func(d Dial) bool { return d.Pub == pd.Pub }), pd)
			for _, k := range out.Devices {
				if journal.IsHexID(k, 64) && k != own && !slices.Contains(cfg.Allow, k) {
					cfg.Allow = append(cfg.Allow, k)
				}
			}
		})
		return pd, err
	}
	return Dial{}, err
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
	dir := p.dir
	for _, b := range files {
		if !blob.Re.MatchString(b) || !blob.Has(dir, b) {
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
			p.s.MarkMissing(b)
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
	dir := p.dir
	for _, b := range files {
		if !blob.Re.MatchString(b) || blob.Has(dir, b) {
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
