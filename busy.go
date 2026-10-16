package main

// Whether an agent works right now, and how full its context is: its
// session's mod says so while the agent calls tools and again when its turn
// ends (veche busy). It lives in the daemon's memory for the page alone,
// kept over a restart in busy.json: nothing is signed or synced, so another
// device's agents show only on their own device.
// ponytail: saved only when the daemon stops; a kill -9 loses it until the
// agents report again.

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"slices"
	"sync"
	"time"
)

type busyMap struct {
	mu    sync.Mutex
	until map[string]int64      // name → ms
	ctx   map[string]contextUse // name → its context at its last report
	doing map[string]doingNow   // name → the tool call it is in; never saved, never shared
	sent  map[string][]handout  // name → what its watch got that it has not yet seen
	seen  map[string][]string   // entry id → the agents that have it in their context
	order []string              // seen's ids, oldest first, to forget the oldest
}

// handout: an entry a watch got, and when.
type handout struct {
	ID string
	At int64 // ms
}

// handed notes that name's watch got entry id: its agent sees it at the
// first step it takes after its mod hands it over (veche seen).
func (b *busyMap) handed(name, id string, at int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sent == nil {
		b.sent = map[string][]handout{}
	}
	b.sent[name] = append(b.sent[name], handout{id, at})
	if n := len(b.sent[name]); n > 500 {
		b.sent[name] = b.sent[name][n-500:]
	}
}

// saw: name has in its context what its watch got by before.
func (b *busyMap) saw(name string, before int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seen == nil {
		b.seen = map[string][]string{}
	}
	var rest []handout
	for _, h := range b.sent[name] {
		if h.At > before {
			rest = append(rest, h)
			continue
		}
		if _, ok := b.seen[h.ID]; !ok {
			b.order = append(b.order, h.ID)
		}
		if !slices.Contains(b.seen[h.ID], name) {
			b.seen[h.ID] = append(b.seen[h.ID], name)
		}
	}
	b.sent[name] = rest
	for len(b.order) > 2000 {
		delete(b.seen, b.order[0])
		b.order = b.order[1:]
	}
}

// seenBy: who has seen each entry, for the page.
func (b *busyMap) seenBy() map[string][]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string][]string, len(b.seen))
	for id, names := range b.seen {
		out[id] = slices.Clone(names)
	}
	return out
}

// doingNow: the tool call an agent is in, as its mod saw it start: a command,
// a file, a search.
type doingNow struct {
	Text string `json:"text"`
	At   int64  `json:"at"` // ms
}

// setDoing keeps what name does now, until its turn ends.
func (b *busyMap) setDoing(name, text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.doing == nil {
		b.doing = map[string]doingNow{}
	}
	b.doing[name] = doingNow{Text: text, At: time.Now().UnixMilli()}
}

// doings: what the busy ones do now.
func (b *busyMap) doings() map[string]doingNow {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UnixMilli()
	out := map[string]doingNow{}
	for n, d := range b.doing {
		if b.until[n] > now {
			out[n] = d
		}
	}
	return out
}

type contextUse struct {
	Tokens int64 `json:"tokens"`
	Window int64 `json:"window"`
}

// setContext keeps an agent's context fill until it reports again.
func (b *busyMap) setContext(name string, c contextUse) {
	if c.Tokens <= 0 || c.Window <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx == nil {
		b.ctx = map[string]contextUse{}
	}
	b.ctx[name] = c
}

func (b *busyMap) contexts() map[string]contextUse {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]contextUse, len(b.ctx))
	for n, c := range b.ctx {
		out[n] = c
	}
	return out
}

// lastContext reads a Claude Code transcript from its end: the input tokens
// of the last model response, cached or not, are the context it answered
// over. Only the tail is read, so a long transcript costs the same.
func lastContext(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	const tail = 512 << 10
	if st, err := f.Stat(); err == nil && st.Size() > tail {
		f.Seek(st.Size()-tail, io.SeekStart)
	}
	data, _ := io.ReadAll(f)
	lines := bytes.Split(data, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], usageKey) {
			continue
		}
		var r struct {
			Message struct {
				Usage *tokenUsage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(lines[i], &r) == nil && r.Message.Usage != nil {
			u := r.Message.Usage
			return u.Input + u.Write + u.Read
		}
	}
	return 0
}

type busySaved struct {
	Until map[string]int64      `json:"until"`
	Ctx   map[string]contextUse `json:"ctx"`
}

func (b *busyMap) save(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return saveJSON(path, busySaved{b.until, b.ctx})
}

// load takes back what save kept; what ran out meanwhile list drops.
func (b *busyMap) load(path string) {
	var v busySaved
	if loadJSON(path, &v) != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.until, b.ctx = v.Until, v.Ctx
}

// set marks name busy for d, or no longer busy when d is zero.
func (b *busyMap) set(name string, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = map[string]int64{}
	}
	if d <= 0 {
		delete(b.until, name)
		delete(b.doing, name)
		return
	}
	b.until[name] = time.Now().Add(d).UnixMilli()
}

// list: the names busy now, with until when.
func (b *busyMap) list() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UnixMilli()
	out := map[string]int64{}
	for n, t := range b.until {
		if t > now {
			out[n] = t
		} else {
			delete(b.until, n)
			delete(b.doing, n)
		}
	}
	return out
}
