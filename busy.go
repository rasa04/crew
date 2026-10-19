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
	"regexp"
	"slices"
	"strings"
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
	paths map[string]string     // name → its transcript, where what it does and has seen are read
	reads map[string]transcriptRead
}

// transcriptRead: what a transcript said at a size and time; one unchanged
// since is not read again, though every open page asks every 2 s.
type transcriptRead struct {
	size int64
	mod  time.Time
	now  transcriptNow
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
	if len(b.sent[name]) == 0 { // nothing handed since the daemon started
		return
	}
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

// setDoing keeps what name does now, until its turn ends; none takes it off.
func (b *busyMap) setDoing(name string, d doingNow) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.doing == nil {
		b.doing = map[string]doingNow{}
	}
	if d.Text == "" {
		delete(b.doing, name)
		return
	}
	b.doing[name] = d
}

// setTranscript: where name's session writes what it does.
func (b *busyMap) setTranscript(name, path string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.paths == nil {
		b.paths = map[string]string{}
	}
	b.paths[name] = path
}

// readTranscripts takes what each agent at work does now and what it has
// taken in from its transcript. Its mod cannot tell: an agent the mod woke
// runs as the mod's own call, and a mod never sees its own calls' steps.
func (b *busyMap) readTranscripts() {
	b.mu.Lock()
	now, paths := time.Now().UnixMilli(), map[string]string{}
	for n, p := range b.paths {
		if b.until[n] > now {
			paths[n] = p
		}
	}
	old := b.reads
	b.mu.Unlock()
	reads := map[string]transcriptRead{} // of the agents at work now, so the agents gone are forgotten
	for n, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		r, ok := old[p]
		if !ok || r.size != fi.Size() || !r.mod.Equal(fi.ModTime()) {
			r = transcriptRead{fi.Size(), fi.ModTime(), readTranscript(p)}
		}
		reads[p] = r
		b.setDoing(n, r.now.doing)
		if r.now.took > 0 {
			b.saw(n, r.now.took)
		}
	}
	b.mu.Lock()
	b.reads = reads
	b.mu.Unlock()
}

// transcriptNow: the tool call a transcript is in, the last with no result
// after it, and when it last took in events its mod handed over.
type transcriptNow struct {
	doing doingNow
	took  int64 // ms
}

var handedKey = "Veche: new events for" // how the mod's events open, for the session and its subagents alike

func readTranscript(path string) transcriptNow {
	var out transcriptNow
	type call struct {
		id string
		d  doingNow
	}
	var open []call
	for _, line := range bytes.Split(tailOf(path, 512<<10), []byte{'\n'}) {
		var r struct {
			Timestamp time.Time `json:"timestamp"`
			Message   struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &r) != nil || len(r.Message.Content) == 0 {
			continue
		}
		at := r.Timestamp.UnixMilli()
		var text string
		var blocks []struct {
			Type      string         `json:"type"`
			ID        string         `json:"id"`
			Name      string         `json:"name"`
			Input     map[string]any `json:"input"`
			ToolUseID string         `json:"tool_use_id"`
			Text      string         `json:"text"`
		}
		if json.Unmarshal(r.Message.Content, &text) != nil {
			json.Unmarshal(r.Message.Content, &blocks)
		}
		for _, bl := range blocks {
			switch bl.Type {
			case "tool_use":
				if t := doingText(bl.Name, bl.Input); t != "" {
					open = append(open, call{bl.ID, doingNow{t, at}})
				}
			case "tool_result":
				open = slices.DeleteFunc(open, func(c call) bool { return c.id == bl.ToolUseID })
			case "text":
				text += bl.Text
			}
		}
		if r.Message.Role == "user" && strings.Contains(text, handedKey) {
			out.took = at
		}
	}
	if len(open) > 0 {
		out.doing = open[len(open)-1].d
	}
	return out
}

// doingText: a tool call as the page shows it while it runs: the command for
// Bash, a file, a search or a page for the rest; none for Veche's and the
// session's own bookkeeping, which the room shows anyway.
func doingText(tool string, in map[string]any) string {
	s := func(k string) string { v, _ := in[k].(string); return v }
	base := func(p string) string { return p[strings.LastIndexAny(p, `/\`)+1:] }
	var t string
	switch tool {
	case "", "SendMessage", "SubagentHandback", "ToolSearch", "TodoWrite":
		return ""
	case "Bash":
		t = "$ " + strings.Join(strings.Fields(masked(s("command"))), " ")
	case "Read", "Edit", "Write":
		t = tool + " " + base(s("file_path"))
	case "Grep", "Glob":
		t = tool + " " + s("pattern")
	case "WebFetch":
		t = tool + " " + s("url")
	case "WebSearch":
		t = tool + " " + s("query")
	case "Agent":
		t = tool + " " + s("description")
	case "Skill":
		t = tool + " " + s("skill")
	default:
		server, name, ok := strings.Cut(strings.TrimPrefix(tool, "mcp__"), "__")
		switch {
		case !strings.HasPrefix(tool, "mcp__") || !ok:
			t = tool
		case server == "veche":
			return ""
		default:
			t = strings.ReplaceAll(strings.TrimPrefix(server, "claude_ai_"), "_", " ") + " · " + name
		}
	}
	if r := []rune(t); len(r) > 200 {
		t = string(r[:200]) + "…"
	}
	return t
}

var (
	secretRe = regexp.MustCompile(`(?i)((?:pass(?:word)?|passwd|pwd|token|secret|api[_-]?key|authorization|cookie)["']?\s*[=:]\s*["']?(?:bearer\s+|basic\s+)?)[^\s"'&;]+`)
	dashPRe  = regexp.MustCompile(`(\s-p)[^\s-]\S*`)
)

// masked: a command with what looks like a secret put out of sight.
// ponytail: a pattern, not a guarantee; secrets stay out of commands anyway,
// and the page shows this on this device alone (no share link gets it).
func masked(command string) string {
	return dashPRe.ReplaceAllString(secretRe.ReplaceAllString(command, "${1}•••"), "${1}•••")
}

// tailOf: the end of a file, at most n bytes; the first line may be cut.
func tailOf(path string, n int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		f.Seek(st.Size()-n, io.SeekStart)
	}
	data, _ := io.ReadAll(f)
	return data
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
	lines := bytes.Split(tailOf(path, 512<<10), []byte{'\n'})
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
