package peer

// The listening side: who a signed request is from, what it may reach, and
// the routes peers and guests trade entries, people and files over.

import (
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
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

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
	out     []string // store.LetOut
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
			http.Error(w, fmt.Sprintf("the two devices' clocks are %s apart: set the time on the wrong one", time.Since(time.UnixMilli(ms)).Abs().Round(time.Second)), http.StatusForbidden)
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

// caught ends the catching up of a peer that dialed: from its asking for the heads it brings its feeds one by one, and
// opens its stream after them. next is that of its new round.
func (n *Node) caught(peer string, next func()) {
	n.mu.Lock()
	was := n.catches[peer]
	n.catches[peer] = next
	n.mu.Unlock()
	if was != nil {
		was()
	}
}

func (n *Node) routes() http.Handler {
	s := n.s
	mux := http.NewServeMux()
	// The heads answer is signed over the request's own signature, so the
	// dialer knows it reached the key it meant to before pushing anything.
	mux.HandleFunc("GET /peer/heads", func(w http.ResponseWriter, r *http.Request) {
		peer, _ := r.Context().Value(peerKey{}).(string)
		heads, pos := s.HeadsFor(peer)
		carried := func(string) bool { return true }
		if sc := scopeOf(r); sc != nil {
			maps.DeleteFunc(heads, func(id string, _ map[string]uint64) bool { return sc.rooms[id] == "" })
			carried = func(id string) bool { return sc.rooms[id] != "" }
		}
		out := map[string]any{"pos": pos, "heads": heads}
		if sc := scopeOf(r); sc != nil && len(sc.out) > 0 { // a crew from before this hears nothing of it
			out["out"] = sc.out
			n.mu.Lock()
			n.told[peer] = n.now()
			n.mu.Unlock()
		}
		if missing := s.MissingFiles(carried); len(missing) > 0 { // files a round failed to bring: the dialer puts those it has
			out["missing"] = missing[:min(len(missing), peerBatch)]
		}
		b, err := json.Marshal(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if scopeOf(r) == nil { // a guest leases nothing here
			n.caught(peer, s.CatchUp())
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
		m, err := s.MergePeople(theirs.People)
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
		if sc := scopeOf(r); sc != nil { // a guest brings their own and their agent's entries to their room, and this device's that it lost, nothing else
			n := len(lines)
			lines = slices.DeleteFunc(lines, func(l []byte) bool {
				f := journal.FeedOfLine(l)
				return len(bytes.TrimSpace(l)) > 0 && (sc.rooms[f[0]] == "" || !sc.authors[f[1]] && !s.Signs(f[1]))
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
		n.caught(peer, nil)
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		backlog, sb := s.Subscribe(store.Filter{Skip: peer}, after)
		defer s.Unsubscribe(sb)
		guest := scopeOf(r) != nil
		send := func(v store.View) error {
			if guest { // a guest hears a room while they are still let in to it
				sc, ok := n.guestScope(peer)
				if sc.rooms[journal.FeedOfLine(v.Raw)[0]] == "" && !showsOut(v, peer) {
					if !ok {
						return errors.New("the guest was let out")
					}
					return nil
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
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Signed for another key (peerClient.do), it came through that key's holder: a host playing its guest's request on
		// to another host would read that one's rooms. A crew from before this names nobody.
		if to := r.URL.Query().Get("to"); to != "" && !strings.EqualFold(to, s.OwnerKey()) {
			http.Error(w, notDialed, http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// showsOut: the entry says this person, or an agent of theirs, left the room: the last they hear of it, so what they
// write there next is refused, not lost.
func showsOut(v store.View, person string) bool {
	var b fold.MemberBody
	return v.Kind == "member" && json.Unmarshal(v.Body, &b) == nil && b.Left && (b.Pub == person || b.Owner == person)
}

// answer writes b signed over the request's own signature (signed checks it).
func (n *Node) answer(w http.ResponseWriter, r *http.Request, b []byte) {
	_, sig := n.s.Sign(headsDigest(r.Header.Get("Crew-Sig"), b))
	w.Header().Set("Crew-Sig", hex.EncodeToString(sig))
	w.Header().Set("Crew-Build", build)
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}
