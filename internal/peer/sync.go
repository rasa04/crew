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
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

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
	big  *http.Client  // for bodies over bigBody
	cut  atomic.Bool   // the last round ended on a file whose connection broke
	lag  time.Duration // how long the last round with feeds left behind waited for another

	mu   sync.Mutex
	part map[string][]byte // the file cut off on its way here, as far as it came: the next try goes on from there
}

// A feed left behind gets another round soon, a full disk may have room by then, and ever later while it lags on.
var lagFirst, lagMost = 15 * time.Second, 5 * time.Minute

// A body counts as sent once the kernel has it, and the kernel may take
// megabytes that a slow link carries for minutes: the answer to a body over
// bigBody is waited for as long as the peer reads it, any other for peerAnswer.
const bigBody = 64 << 10

var peerAnswer = 20 * time.Second

// stay follows no redirect: a peer answers itself, and another person's would send this daemon to a program of this
// device or its network, which trusts who comes from here.
func stay(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func newPeerClient(s *store.Store, dir string, pd Dial) *peerClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 20 * time.Second}
	if pd.Room == "" { // one's own device; a guest's dial goes where the invite says, as it always did
		dialer.Control = dialTailnet
	}
	client := func(answer time.Duration) *http.Client {
		return &http.Client{CheckRedirect: stay, Transport: &http.Transport{DialContext: dialer.DialContext, ResponseHeaderTimeout: answer}}
	}
	return &peerClient{s: s, dir: dir, conf: pd, hc: client(peerAnswer), big: client(peerRead)}
}

func (p *peerClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	return p.doFrom(ctx, method, path, body, 0)
}

// doFrom asks for the answer without its first bytes, as many as from.
func (p *peerClient) doFrom(ctx context.Context, method, path string, body []byte, from int) (*http.Response, error) {
	at := "?"
	if strings.Contains(path, "?") {
		at = "&"
	}
	// Whom it is for goes under the signature: it opens nothing at another who takes this key.
	req, err := http.NewRequestWithContext(ctx, method, "http://"+p.conf.Addr+path+at+"to="+p.conf.Pub, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	pub, sig := p.s.Sign(requestDigest(method, req.URL.RequestURI(), ts, body))
	req.Header.Set("Crew-Key", pub)
	req.Header.Set("Crew-Time", ts)
	req.Header.Set("Crew-Sig", hex.EncodeToString(sig))
	req.Header.Set("Crew-Build", build)
	if from > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
	}
	hc := p.hc
	if len(body) > bigBody {
		hc = p.big
	}
	resp, err := hc.Do(req)
	if err != nil {
		if e := (*url.Error)(nil); errors.As(err, &e) {
			e.URL = "http://" + p.conf.Addr + path // crew peer and the page show it: no key in the middle
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && (from == 0 || resp.StatusCode != http.StatusPartialContent) {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, &answered{resp.StatusCode, fmt.Errorf("%s %s: %s %s", method, path, plain(resp.Status), plain(string(b)))}
	}
	return resp, nil
}

// answered: the peer said no, and with what status.
type answered struct {
	code int
	error
}

// plain: another Crew's words as one short line, as crew peer, the page and the log show them: with a line break, or an
// order to the terminal, they would show something else than an answer of theirs.
func plain(s string) string {
	if len(s) > 512 {
		s = s[:512]
	}
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "")))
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
		return &refused{plain(out.Error)}
	}
	return nil
}

// refused is a push the peer took apart from some entries: the connection
// is fine, those entries are not.
type refused struct{ msg string }

func (e *refused) Error() string { return "peer refused: " + e.msg }

// gone is a connection that does not carry even a small question any more.
type gone struct{ error }

// namesFirst: the authors of a room's feeds in the order to carry them. The host's own feed says who the guests are, and
// a person's who their agents are: words that came before it stood under a key, not a name, in what woke an agent.
func namesFirst(authors map[string]uint64, names func(pub string) int) []string {
	rank := map[string]int{}
	for a := range authors {
		rank[a] = names(a)
	}
	return slices.SortedFunc(maps.Keys(authors), func(a, b string) int { return cmp.Compare(rank[b], rank[a]) })
}

// lanes carries entries on in their feeds' order, each after the files it names are across. A file on a slow link takes
// minutes: it holds back its own feed, and those new to the room that it has yet to name. Files cross one at a time.
type lanes struct {
	names func(pub string) int       // store.Names
	waits func(line []byte) bool     // it names a file still to cross
	files func(line []byte) error    // takes them across
	pass  func(lines [][]byte) error // the entries themselves
	stuck func(err error)            // a feed went no further: the rest of it is for a later round
	ctx   context.Context            // the round's
	work  *sync.WaitGroup

	one  sync.Mutex // the file crossing now
	mu   sync.Mutex
	held map[[2]string][][]byte      // a feed behind a file, or stuck → what comes after
	on   map[[2]string]chan struct{} // a person's feed behind a file → closed once it is across, or stuck
}

// take carries on lines of one feed: at once, up to the first that waits for a file, and the rest behind it. What does
// not pass at once is its error; the feed is held then too.
func (l *lanes) take(lines [][]byte) error {
	feed := journal.FeedOfLine(lines[0])
	l.mu.Lock()
	q, held := l.held[feed]
	n := slices.IndexFunc(lines, l.waits)
	names := l.names(feed[1])
	var naming []chan struct{} // the feeds that may have yet to say who this one is
	if !held && begins(lines[0]) {
		for f, c := range l.on {
			if f[0] == feed[0] && l.names(f[1]) > names {
				naming, n = append(naming, c), 0
			}
		}
	}
	var on chan struct{}
	if !held && n >= 0 && names > 0 {
		if l.on == nil {
			l.on = map[[2]string]chan struct{}{}
		}
		on = make(chan struct{})
		l.on[feed] = on
	}
	switch {
	case held:
		n = 0
		l.held[feed] = append(q, lines...)
	case n < 0:
		n = len(lines)
	default:
		l.hold(feed, lines[n:])
	}
	l.mu.Unlock()
	if n > 0 {
		if err := l.pass(lines[:n]); err != nil {
			l.mu.Lock()
			l.hold(feed, nil)
			l.mu.Unlock()
			l.across(feed, on)
			return err
		}
	}
	if !held && n < len(lines) {
		l.work.Go(func() {
			defer l.across(feed, on)
			for _, c := range naming {
				select {
				case <-c:
				case <-l.ctx.Done():
				}
			}
			l.carry(feed)
		})
	}
	return nil
}

// across: a person's feed waits for no file any more, or goes no further: who waited for it goes on.
func (l *lanes) across(feed [2]string, on chan struct{}) {
	if on != nil {
		l.mu.Lock()
		if l.on[feed] == on {
			delete(l.on, feed)
		}
		l.mu.Unlock()
		close(on)
	}
}

// begins: the line is its feed's first.
func begins(line []byte) bool {
	_, e, err := journal.Decode(line)
	return err == nil && e.Seq == 1
}

func (l *lanes) hold(feed [2]string, lines [][]byte) {
	if l.held == nil {
		l.held = map[[2]string][][]byte{}
	}
	l.held[feed] = slices.Clone(lines)
}

func (l *lanes) crossing() bool {
	free := l.one.TryLock()
	if free {
		l.one.Unlock()
	}
	return !free
}

func (l *lanes) holds(feed [2]string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, held := l.held[feed]
	return held
}

// carry takes a held feed on, file by file, until nothing of it is left.
func (l *lanes) carry(feed [2]string) {
	for l.ctx.Err() == nil {
		l.mu.Lock()
		q := l.held[feed]
		if len(q) == 0 {
			delete(l.held, feed)
			l.mu.Unlock()
			return
		}
		n, size := 1, len(q[0])
		for n < min(len(q), peerBatch) && size+len(q[n]) < store.FeedBytes && !l.waits(q[n]) {
			size += len(q[n]) + 1
			n++
		}
		l.held[feed] = q[n:]
		l.mu.Unlock()
		l.one.Lock()
		err := l.files(q[0])
		l.one.Unlock()
		if err == nil {
			err = l.pass(q[:n])
		}
		if err != nil {
			l.stuck(err)
			return
		}
	}
}

// syncOnce catches both sides up, then relays new entries both ways until
// the connection breaks.
func (p *peerClient) syncOnce(ctx context.Context, setState func(func(*State))) (err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	s := p.s
	var work sync.WaitGroup // what goes on beside the round ends with it
	defer func() {
		if errors.Is(err, context.Canceled) { // what ended the round, not what it was at then
			err = context.Cause(ctx)
		}
		cancel(nil)
		work.Wait()
	}()
	began := time.Now()
	lag := make(chan error, 1)
	stuck := func(err error) {
		if ctx.Err() != nil {
			return
		}
		if errors.As(err, new(*gone)) || errors.As(err, new(*url.Error)) && !p.cut.Swap(true) {
			cancel(err) // the connection broke on it: the next round tries it at once, but not twice in a row
			return
		}
		log.Printf("peer %s: %v", p.conf.Addr, err)
		select {
		case lag <- err:
		default:
		}
	}
	in := &lanes{ctx: ctx, work: &work, stuck: stuck,
		names: func(pub string) int {
			if pub == p.conf.Pub { // may be news here, and hosts the room or is this person's too
				return 2
			}
			return s.Names(pub)
		},
		waits: func(l []byte) bool {
			return slices.ContainsFunc(blob.Of(l), func(b string) bool { return blob.Re.MatchString(b) && !blob.Has(p.dir, b) })
		},
		files: func(l []byte) error { // before the entry, so the page never shows a file that is not here
			if err := p.fetchFiles(ctx, blob.Of(l)); err != nil {
				stuck(err)
			}
			return ctx.Err() // else its words go on without it, and another round asks again
		},
		pass: func(ls [][]byte) error { _, err := s.Ingest(ls, p.conf.Pub); return err }}
	out := &lanes{ctx: ctx, work: &work, stuck: stuck, names: s.Names,
		waits: func(l []byte) bool {
			return slices.ContainsFunc(blob.Of(l), func(b string) bool { return blob.Re.MatchString(b) && blob.Has(p.dir, b) })
		},
		files: func(l []byte) error { return p.sendFiles(ctx, blob.Of(l)) },
		pass: func(ls [][]byte) error {
			err := p.push(ctx, ls)
			if err == nil {
				setState(func(st *State) { st.LastSync = time.Now().UnixMilli() })
			} else if errors.As(err, new(*refused)) && strings.Contains(err.Error(), "fork") {
				f := journal.FeedOfLine(ls[0])
				s.Doubt(p.conf.Pub, f[0], f[1])
			}
			return err
		}}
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
		Out     []string // rooms it let this person out of, by id; nor this
	}
	if err := json.Unmarshal(body, &remote); err != nil {
		return err
	}
	if p.conf.Room != "" && slices.Contains(remote.Out, journal.RoomID(p.conf.Room)) {
		return cmp.Or(s.TakenOut(p.conf.Room), fmt.Errorf("taken out of %s: ask for a new invite", p.conf.Room))
	}
	// Files a broken-off round left behind get another try.
	work.Go(func() {
		in.one.Lock()
		defer in.one.Unlock()
		if err := p.fetchFiles(ctx, s.MissingFiles(p.carriesRoom)); err != nil {
			stuck(err)
		}
	})
	caught := s.CatchUp()
	defer caught()
	var feedErr error // the first feed that would not sync; the rest go on, and its live entries wait for another round
	local, _ := s.HeadsFor(p.conf.Pub)
	for room, authors := range remote.Heads {
		if !p.carriesRoom(room) {
			continue
		}
		for _, author := range namesFirst(authors, in.names) {
			for have, seq := local[room][author], authors[author]; have < seq; {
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
				feed := [2]string{room, author}
				lines = slices.DeleteFunc(lines, func(l []byte) bool { return journal.FeedOfLine(l) != feed }) // nor another room's, which a host may send
				if len(lines) == 0 {
					break // the peer had nothing new after all
				}
				if err := in.take(lines); err != nil {
					// A bad feed stays behind; the others still sync.
					log.Printf("peer %s: %v", p.conf.Addr, err)
					feedErr = cmp.Or(feedErr, err)
					if have > 0 { // the peer's own, and it went another way there: this entry tells it, and it makes one of the two
						p.push(ctx, s.FeedAfter(room, author, have-1, 1))
					}
					break
				}
				next := have + uint64(len(lines)) // a feed's lines run on from seq have+1
				if !in.holds(feed) {
					next = min(next, s.Heads()[room][author])
				}
				if next == have {
					break
				}
				have = next
			}
		}
	}
	caught()
	// The files the peer lacks, of the rooms this dial carries: after the pull, whose entries name them here too.
	work.Go(func() {
		out.one.Lock()
		defer out.one.Unlock()
		if err := p.sendFiles(ctx, s.NamedIn(remote.Missing, p.carriesRoom)); err != nil {
			stuck(err)
		}
	})
	for room, authors := range s.Heads() {
		if !p.carriesRoom(room) {
			continue
		}
		for _, author := range namesFirst(authors, out.names) {
			seq := authors[author]
			if p.conf.Room != "" && !s.LetIn(room, author) && !s.HostSigns(room, author) {
				continue // the guest's own business there: their orchestrator put the room away
			}
			for theirs := remote.Heads[room][author]; theirs < seq; {
				lines := s.FeedAfter(room, author, theirs, peerBatch)
				if len(lines) == 0 {
					break
				}
				if err := out.take(lines); errors.As(err, new(*refused)) {
					log.Printf("peer %s: %v", p.conf.Addr, err)
					feedErr = cmp.Or(feedErr, err)
					break
				} else if err != nil {
					return err
				}
				theirs += uint64(len(lines)) // a feed's lines run on from seq theirs+1
			}
		}
	}
	var retry <-chan time.Time // feeds left behind (a clock ahead, a full disk) get another round
	lags := func(err error) {
		if feedErr = cmp.Or(feedErr, err); feedErr != nil && retry == nil {
			if time.Since(began) > lagMost { // all was well for long: this lag is a new one
				p.lag = 0
			}
			p.lag = min(max(2*p.lag, lagFirst), lagMost)
			retry = time.After(p.lag)
			setState(func(st *State) { st.Error = "some feeds lag: " + feedErr.Error() })
		}
	}
	setState(func(st *State) { st.Connected, st.LastSync, st.Error = true, time.Now().UnixMilli(), "" })
	lags(nil)

	// The stream's end is the round's: a file on its way to a peer that hung
	// would wait for it on and on.
	work.Go(func() { cancel(p.stream(ctx, remote.Pos, in)) })
	var people <-chan time.Time // traded now and every peopleEvery, with one's own devices only
	if p.conf.Room == "" {
		people = time.After(0)
	}
	logged := "" // a trade that fails the same way, an older peer's, is logged once
	for {
		select {
		case err := <-lag:
			lags(err)
		case <-retry:
			if in.crossing() || out.crossing() { // a new round would begin that file anew
				retry = time.After(lagFirst)
				continue
			}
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
			if p.sends(v.Raw) {
				if err := out.take([][]byte{v.Raw}); err != nil {
					return err // refused too: a feed is out of step, the next round catches it up
				}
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

const notDialed = "the peer at this address does not hold the key it was dialed with"

// signed checks an answer came from the key this dial meant to reach.
func (p *peerClient) signed(resp *http.Response, body []byte) error {
	pub, _ := hex.DecodeString(p.conf.Pub)
	sig, _ := hex.DecodeString(resp.Header.Get("Crew-Sig"))
	if len(sig) == 0 {
		return errors.New("the peer runs an older crew that does not sign its heads; upgrade it")
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, headsDigest(resp.Request.Header.Get("Crew-Sig"), body), sig) {
		return errors.New(notDialed)
	}
	return nil
}

// stream takes in what the peer relays live. An entry that does not fit ends
// the round so the next one catches its feed up — unless the feed already
// failed this round; then it waits for the next one quietly. A peer hung
// alive keeps its connection and says nothing, not even its pings: that ends
// the round too.
func (p *peerClient) stream(ctx context.Context, after uint64, in *lanes) error {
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
		silent.Reset(peerSilence)
		if line, ok := bytes.CutPrefix(sc.Bytes(), []byte("data: ")); ok && p.carries(line) {
			if err := in.take([][]byte{bytes.Clone(line)}); err != nil {
				return err
			}
		}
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
		p.cut.Store(false)
	}
	return nil
}

// fetchFiles gets from the peer those of files this device lacks. Its error is of the first that did not come though the
// peer may have it.
func (p *peerClient) fetchFiles(ctx context.Context, files []string) (left error) {
	dir := p.dir
	p.mu.Lock()
	maps.DeleteFunc(p.part, func(b string, _ []byte) bool { return blob.Has(dir, b) }) // whole from another device since
	p.mu.Unlock()
	for _, b := range files {
		if !blob.Re.MatchString(b) || blob.Has(dir, b) {
			continue
		}
		p.mu.Lock()
		had := p.part[b]
		delete(p.part, b)
		p.mu.Unlock()
		keep := func(data []byte) { // one file at a time, till it is whole: up to blob.MaxSize of memory
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(data) > 0 && len(p.part) == 0 {
				p.part = map[string][]byte{b: data}
			}
		}
		resp, err := p.doFrom(ctx, http.MethodGet, "/peer/blob/"+b, nil, len(had))
		if errors.As(err, new(*url.Error)) {
			keep(had)
			return err // the connection is gone: each file of a long list would wait it out in turn
		}
		var data []byte
		if err == nil {
			if resp.StatusCode == http.StatusPartialContent {
				data = had
			}
			var more []byte
			more, err = io.ReadAll(io.LimitReader(resp.Body, blob.MaxSize+1))
			resp.Body.Close()
			if data = append(data, more...); err != nil {
				keep(data)
			} else {
				sha, ext, _ := strings.Cut(b, ".")
				_, err = blob.Put(dir, "x."+ext, bytes.NewReader(data), sha)
			}
		}
		if no := (*answered)(nil); had == nil && errors.As(err, &no) && no.code < http.StatusInternalServerError {
			continue // the peer lacks it too; another may have it
		}
		switch {
		case err == nil:
			p.cut.Store(false)
		case errors.Is(err, blob.ErrHash): // nor has it whole
			log.Printf("peer %s: blob %s: %v", p.conf.Addr, b, err)
		case left == nil:
			left = fmt.Errorf("blob %s: %w", b, err)
		}
	}
	return left
}
