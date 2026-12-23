package peer

// The dialing side: one round with a peer, the stream that starts the next,
// and the files entries name.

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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/store"
)

// State: a dial and how it stands, as crew peer and the page show it.
type State struct {
	Dial
	Connected bool   `json:"connected"`
	LastSync  int64  `json:"last_sync,omitempty"`
	Error     string `json:"error,omitempty"`
	Build     string `json:"build,omitempty"` // the peer's, as its heads answer told it

	stop context.CancelFunc // ends the dial
}

type peerClient struct {
	s    *store.Store
	dir  string
	conf Dial
	hc   *http.Client
	big  *http.Client // for bodies over bigBody
}

// A body counts as sent once the kernel has it, and the kernel may take
// megabytes that a slow link carries for minutes: the answer to a body over
// bigBody is waited for as long as the peer reads it, any other for peerAnswer.
const bigBody = 64 << 10

var peerAnswer = 20 * time.Second

func newPeerClient(s *store.Store, dir string, pd Dial) *peerClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 20 * time.Second}
	if pd.Room == "" { // one's own device; a guest's dial goes where the invite says, as it always did
		dialer.Control = dialTailnet
	}
	client := func(answer time.Duration) *http.Client {
		return &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext, ResponseHeaderTimeout: answer}}
	}
	return &peerClient{s: s, dir: dir, conf: pd, hc: client(peerAnswer), big: client(peerRead)}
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
	hc := p.hc
	if len(body) > bigBody {
		hc = p.big
	}
	resp, err := hc.Do(req)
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

// gone is a connection that does not carry even a small question any more.
type gone struct{ error }

// syncOnce catches both sides up, then relays new entries both ways until
// the connection breaks.
func (p *peerClient) syncOnce(ctx context.Context, setState func(func(*State))) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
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
				lines = slices.DeleteFunc(lines, func(l []byte) bool { return !p.carries(l) }) // as the live stream takes: a host may send another room's
				p.fetchBlobs(ctx, lines)                                                       // before the entries, so the page never shows a file that is not here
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
	if err := p.sendFiles(ctx, s.NamedIn(remote.Missing, p.carriesRoom)); errors.As(err, new(*gone)) {
		return err
	} else if err != nil {
		log.Printf("peer %s: %v", p.conf.Addr, err)
	}
	for room, authors := range s.Heads() {
		if !p.carriesRoom(room) {
			continue
		}
		for author, seq := range authors {
			if p.conf.Room != "" && !s.LetIn(room, author) {
				continue // the guest's own business there: their orchestrator put the room away
			}
			for theirs := remote.Heads[room][author]; theirs < seq; {
				lines := s.FeedAfter(room, author, theirs, peerBatch)
				if len(lines) == 0 {
					break
				}
				err := p.sendBlobs(ctx, lines) // a file the peer will not take holds back its feed, not the round
				if errors.As(err, new(*gone)) {
					return err
				}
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

	// The stream's end is the round's: a file on its way to a peer that hung
	// would wait for it on and on.
	go func() { cancel(p.stream(ctx, remote.Pos, bad)) }()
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
			err := p.people(ctx)
			if ctx.Err() != nil {
				continue
			}
			if err != nil && err.Error() != logged {
				logged = err.Error()
				log.Printf("peer %s: people: %v", p.conf.Addr, err)
			}
			setState(func(st *State) {
				const lag = "names, pictures and rights lag: "
				if err != nil && st.Error == "" {
					st.Error = lag + err.Error()
				} else if err == nil && strings.HasPrefix(st.Error, lag) {
					st.Error = ""
				}
			})
		case v, ok := <-sb.C:
			if !ok {
				return errors.New("fell behind; resyncing")
			}
			if !bad[journal.FeedOfLine(v.Raw)] && p.sends(v.Raw) {
				if err := p.sendBlobs(ctx, [][]byte{v.Raw}); err != nil {
					return err
				}
				if err := p.push(ctx, [][]byte{v.Raw}); err != nil {
					return err // refused too: a feed is out of step, the next round catches it up
				}
				setState(func(st *State) { st.LastSync = time.Now().UnixMilli() })
			}
		case <-ctx.Done():
			return context.Cause(ctx)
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
	if _, err := p.s.MergePeople(out.People); err != nil {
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
// failed this round; then it waits for the next one quietly. A peer hung
// alive keeps its connection and says nothing, not even its pings: that ends
// the round too.
func (p *peerClient) stream(ctx context.Context, after uint64, bad map[[2]string]bool) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	silent := time.AfterFunc(peerSilence, func() { cancel(fmt.Errorf("the peer has been silent for %s", peerSilence)) })
	defer silent.Stop()
	resp, err := p.do(ctx, http.MethodGet, "/peer/stream?after="+strconv.FormatUint(after, 10), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4*journal.MaxBody)
	for sc.Scan() {
		silent.Stop() // the files an entry names take their own time
		if line, ok := bytes.CutPrefix(sc.Bytes(), []byte("data: ")); ok && p.carries(line) {
			line = bytes.Clone(line)
			p.fetchBlobs(ctx, [][]byte{line})
			if _, err := p.s.Ingest([][]byte{line}, p.conf.Pub); err != nil && !bad[journal.FeedOfLine(line)] {
				return err
			}
		}
		silent.Reset(peerSilence)
	}
	if err := cmp.Or(context.Cause(ctx), sc.Err()); err != nil {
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

// sends: a live entry is for the peer: of a room this dial carries, and a host of an author let in to it.
func (p *peerClient) sends(line []byte) bool {
	f := journal.FeedOfLine(line)
	return p.carriesRoom(f[0]) && (p.conf.Room == "" || p.s.LetIn(f[0], f[1]))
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
		resp, err := p.do(ctx, http.MethodHead, "/peer/blob/"+b, nil)
		if err == nil {
			resp.Body.Close()
			continue
		}
		if errors.As(err, new(*url.Error)) {
			return &gone{err}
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
		if resp, err = p.do(ctx, http.MethodPut, "/peer/blob/"+b, data); err != nil {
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
		if errors.As(err, new(*url.Error)) {
			return // the connection is gone: each file of a long list would wait it out in turn
		}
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
