package agent

// Whether an agent works right now, and how full its context is: its
// session's mod says so while the agent calls tools and again when its turn
// ends (crew busy). It lives in the daemon's memory for the page alone,
// kept over a restart in busy.json: nothing is signed or synced, so another
// device's agents show only on their own device.
// ponytail: written busySaveEvery after a change, so a kill -9 loses that
// last stretch: a turn that ended in it shows at work until its report runs
// out (3 min by default).

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

type Busy struct {
	mu     sync.Mutex
	until  map[string]int64      // name → ms
	ctx    map[string]ContextUse // name → its context at its last report
	doing  map[string]DoingNow   // name → the tool call it is in; never saved, never shared
	sent   map[string][]handout  // name → what its watch got that it has not yet seen
	seen   map[string][]string   // entry id → the agents that have it in their context
	order  []string              // seen's ids, oldest first, to forget the oldest
	seenAt int64                 // when seen last changed, ms: a page that has it as it is is not sent it again
	paths  map[string]string     // name → its transcript, where what it does and has seen are read
	reads  map[string]transcriptRead
	limits map[string]int64     // name → when the usage limit it stands at resets, ms
	asks   map[string]AskingNow // name → the call it waits to be let run, in its session's window
	file   string               // busy.json, once Load named it
	soon   *time.Timer          // the write the changes since the last one wait for
}

// busySaveEvery: how long a change waits to be written. Agents report at
// every tool call, several a second between them; one write per 5 s at most
// keeps the disk quiet and loses little to a crash next to the 3 minutes a
// report holds an agent busy.
var busySaveEvery = 5 * time.Second

// changed has what Save keeps written soon, once for all the changes
// meanwhile; b.mu is held.
func (b *Busy) changed() {
	if b.file == "" || b.soon != nil {
		return
	}
	path := b.file
	b.soon = time.AfterFunc(busySaveEvery, func() {
		if err := b.Save(path); err != nil {
			log.Printf("busy: %v", err)
		}
	})
}

// AskingNow: a call its session asks the human to let run (its
// PermissionRequest hook, crew asking); the agent waits on it until the
// call's result is in Path, the transcript the call is in.
type AskingNow struct {
	Text string `json:"text"`
	Host string `json:"host,omitempty"` // the session's own name, whose window shows the prompt
	At   int64  `json:"at"`             // ms
	Path string `json:"-"`
}

// PromptText: a call as its prompt is told, the same from a hook's input and
// from a transcript: what the page shows it doing, or its tool's name.
func PromptText(tool string, in map[string]any) string { return cmp.Or(doingText(tool, in), tool) }

// SubagentPath: the transcript of a subagent of the session whose transcript is main.
func SubagentPath(main, agentID string) string {
	return filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-"+agentID+".jsonl")
}

// NameAt: whose transcript path is, as their mod reported it.
func (b *Busy) NameAt(path string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for n, p := range b.paths {
		if filepath.Clean(p) == filepath.Clean(path) {
			return n
		}
	}
	return ""
}

// AskerOf: the agent a prompt in the session of transcript main holds up —
// the subagent whose call it is, or the one that started it (a helper run
// under a role's agent), up to the session itself. A subagent is known by
// its mod's report or by the Crew name it was started with.
func (b *Busy) AskerOf(main, agentID string, known func(string) bool) string {
	for id := agentID; id != ""; {
		p := SubagentPath(main, id)
		if n := b.NameAt(p); n != "" {
			return n
		}
		var meta struct {
			Description   string `json:"description"`
			ParentAgentID string `json:"parentAgentId"`
		}
		raw, err := os.ReadFile(strings.TrimSuffix(p, ".jsonl") + ".meta.json")
		if err != nil || json.Unmarshal(raw, &meta) != nil {
			break
		}
		if known(meta.Description) {
			return meta.Description
		}
		id = meta.ParentAgentID
	}
	return b.NameAt(main)
}

// SetAsking: name waits on the human to let a call run.
func (b *Busy) SetAsking(name string, a AskingNow) {
	b.mu.Lock()
	defer b.mu.Unlock()
	put(&b.asks, name, a)
	b.changed()
}

// Asking: who waits on a prompt now, for the page.
func (b *Busy) Asking() map[string]AskingNow {
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.asks)
}

// transcriptRead: what a transcript said at a size and time; one unchanged
// since is not read again, though every open page asks every 2 s, and of one
// that grew only what it grew by.
type transcriptRead struct {
	size  int64
	mod   time.Time
	end   int64  // read up to here
	reply string // the model's last, by its id
	calls []openCall
	now   transcriptNow
}

// openCall: a call with no result yet.
type openCall struct {
	id, text string
	d        DoingNow
}

// handout: an entry a watch got, and when.
type handout struct {
	ID string
	At int64 // ms
}

// Handed notes that name's watch got entry id: its agent sees it at the
// first step it takes after its mod hands it over (ReadTranscripts).
func (b *Busy) Handed(name, id string, at int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	put(&b.sent, name, append(b.sent[name], handout{id, at}))
	if n := len(b.sent[name]); n > 500 {
		b.sent[name] = b.sent[name][n-500:]
	}
}

// saw: name has in its context what its watch got by before.
func (b *Busy) saw(name string, before int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.sent[name]) == 0 { // nothing handed since the daemon started
		return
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
			put(&b.seen, h.ID, append(b.seen[h.ID], name))
			b.seenAt = max(time.Now().UnixMilli(), b.seenAt+1)
		}
	}
	b.sent[name] = rest
	for len(b.order) > 2000 {
		delete(b.seen, b.order[0])
		b.order = b.order[1:]
	}
}

// SeenSince: who has seen each entry, for the page, and when that last changed; none when at, as the page has it, is
// that. A page asks every 2 s, and two thousand entries are 160 KB.
func (b *Busy) SeenSince(at int64) (map[string][]string, int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if at == b.seenAt {
		return nil, at
	}
	out := make(map[string][]string, len(b.seen))
	for id, names := range b.seen {
		out[id] = slices.Clone(names)
	}
	return out, b.seenAt
}

// DoingNow: the tool call an agent is in, as its mod saw it start: a command,
// a file, a search.
type DoingNow struct {
	Text string `json:"text"`
	At   int64  `json:"at"` // ms
}

// setDoing keeps what name does now, until its turn ends; none takes it off.
func (b *Busy) setDoing(name string, d DoingNow) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if d.Text == "" {
		delete(b.doing, name)
		return
	}
	put(&b.doing, name, d)
}

// SetTranscript: where name's session writes what it does.
func (b *Busy) SetTranscript(name, path string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.paths[name] != path {
		put(&b.paths, name, path)
		b.changed()
	}
}

// ReadTranscripts takes what each agent at work does now and what it has
// taken in from its transcript; a turn that began and ended with no page in
// sight is read later, while what its watch got waits to be seen. Its mod cannot tell: an agent the mod woke
// runs as the mod's own call, and a mod never sees its own calls' steps.
func (b *Busy) ReadTranscripts() {
	b.mu.Lock()
	now, paths := time.Now().UnixMilli(), map[string]string{}
	for n, p := range b.paths {
		if b.until[n] > now || len(b.sent[n]) > 0 || wroteSince(p, now-24*time.Hour.Milliseconds()) { // one the usage limit stopped is at rest
			paths[n] = p
		}
	}
	asks := maps.Clone(b.asks)
	old := b.reads
	b.mu.Unlock()
	limits := map[string]int64{}
	reads := map[string]transcriptRead{} // of the agents at work now or lately, so the agents gone are forgotten
	read := func(p string) (transcriptRead, bool) {
		if r, ok := reads[p]; ok {
			return r, true
		}
		fi, err := os.Stat(p)
		if err != nil {
			return transcriptRead{}, false
		}
		r, ok := old[p]
		if !ok || r.size != fi.Size() || !r.mod.Equal(fi.ModTime()) {
			if fi.Size() <= r.size { // written anew
				r = transcriptRead{}
			}
			r = readTranscript(p, r)
			r.size, r.mod = fi.Size(), fi.ModTime()
		}
		reads[p] = r
		return r, true
	}
	for n, p := range paths {
		r, ok := read(p)
		if !ok {
			continue
		}
		b.setDoing(n, r.now.doing)
		if r.now.tokens != old[p].now.tokens { // a reply since the last look; its report says the window, and the count over one read already
			b.SetContext(n, ContextUse{r.now.tokens, b.Contexts()[n].Window})
		}
		if r.now.took > 0 {
			b.saw(n, r.now.took)
		}
		if r.now.limit > now {
			limits[n] = r.now.limit
		}
	}
	// A prompt is answered once its call has a result, let run or refused. Its
	// first seconds are its own: the hook may run before the call is written.
	var answered []string
	for n, a := range asks { // a prompt outlasts its agent's beat: read whether busy or not
		if r, ok := read(a.Path); now-a.At > 5000 && !(ok && slices.Contains(r.now.open, a.Text)) {
			answered = append(answered, n)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, n := range answered {
		if b.asks[n].At == asks[n].At { // not a newer prompt meanwhile
			delete(b.asks, n)
			b.changed()
		}
	}
	b.reads, b.limits = reads, limits
}

func wroteSince(path string, ms int64) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.ModTime().UnixMilli() > ms
}

// Limits: the agents the usage limit stopped, with when it resets, as of the last ReadTranscripts.
func (b *Busy) Limits() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.limits)
}

// limitRe: what Claude Code says in the model's place at the usage limit: «You've hit your 5-hour limit · resets
// 6:40am (Asia/Tashkent)»; a week's names the day as well.
var limitRe = regexp.MustCompile(`^You've hit your .*limit · resets (?:([A-Z][a-z]{2} \d{1,2})(?:,| at) )?(\d{1,2})(:\d\d)?([ap]m)(?: \(([\w/+-]+)\))?`)

// limitEnd: when the limit a reply of the given time tells of resets, ms; 0: it tells of none.
func limitEnd(text string, at time.Time) int64 {
	m := limitRe.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	zone, err := time.LoadLocation(m[5])
	if err != nil || m[5] == "" {
		zone = time.Local
	}
	at = at.In(zone)
	t, err := time.ParseInLocation("Jan 2 2006 3:04pm", cmp.Or(m[1], at.Format("Jan 2"))+at.Format(" 2006 ")+m[2]+cmp.Or(m[3], ":00")+m[4], zone)
	if err != nil {
		return 0
	}
	if t.Before(at) { // of an hour alone, tomorrow's; of a day, the next year's
		if m[1] == "" {
			t = t.AddDate(0, 0, 1)
		} else {
			t = t.AddDate(1, 0, 0)
		}
	}
	return t.UnixMilli()
}

// transcriptNow: the tool call a transcript is in, the last with no result
// after it, and when it last took in events its mod handed over.
type transcriptNow struct {
	doing  DoingNow
	took   int64    // ms
	tokens int64    // the context its last reply answered over
	limit  int64    // its last reply says the usage limit is hit: when that resets, ms
	open   []string // the calls with no result yet, as PromptText tells them
}

// handedRe: how the mod's events open, for the session itself (frame) and for
// its subagents (forSubagent), on a line of their own in whatever carries them.
var handedRe = regexp.MustCompile(`(?m)^Crew(?:: ?| → )`)

// readTranscript goes on from where old stopped, over the last 512 KB at most.
func readTranscript(path string, old transcriptRead) transcriptRead {
	out := transcriptRead{end: old.end, reply: old.reply, calls: slices.Clone(old.calls), now: transcriptNow{took: old.now.took, tokens: old.now.tokens, limit: old.now.limit}}
	data, at := tailFrom(path, 512<<10, old.end)
	for line := range bytes.SplitAfterSeq(data, []byte{'\n'}) {
		at += int64(len(line))
		var r struct {
			Type      string    `json:"type"`
			Timestamp time.Time `json:"timestamp"`
			Message   struct {
				ID      string          `json:"id"`
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
				Usage   tokenUsage      `json:"usage"`
			} `json:"message"`
			Attachment struct {
				Type   string          `json:"type"`
				Prompt json.RawMessage `json:"prompt"`
			} `json:"attachment"`
		}
		// The turns alone, and what was said to an agent at work: a copy of a request (api-request-blob) repeats its
		// calls with no time and no results after it.
		err := json.Unmarshal(line, &r)
		if err == nil || bytes.HasSuffix(line, []byte{'\n'}) { // one still being written is read again, whole
			out.end = at
		}
		if err != nil {
			continue
		}
		if r.Type == "attachment" && r.Attachment.Type == "queued_command" {
			r.Type, r.Message.Role, r.Message.Content = "user", "user", r.Attachment.Prompt
		}
		if len(r.Message.Content) == 0 || r.Type != "assistant" && r.Type != "user" || r.Timestamp.IsZero() {
			continue
		}
		if r.Type == "assistant" && r.Message.ID != out.reply { // it answers over every call before it: one with no result was cut
			out.reply, out.calls = r.Message.ID, nil
		}
		out.now.tokens = cmp.Or(r.Message.Usage.context(), out.now.tokens) // one Claude Code wrote itself (a limit hit) counts none
		ms := r.Timestamp.UnixMilli()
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
				t := doingText(bl.Name, bl.Input)
				out.calls = append(out.calls, openCall{bl.ID, cmp.Or(t, bl.Name), DoingNow{t, ms}})
			case "tool_result":
				out.calls = slices.DeleteFunc(out.calls, func(c openCall) bool { return c.id == bl.ToolUseID })
			case "text":
				text += bl.Text
			}
		}
		if r.Type == "assistant" {
			out.now.limit = 0
			if r.Message.Usage.context() == 0 { // Claude Code's own words, no model's
				out.now.limit = limitEnd(text, r.Timestamp)
			}
		}
		if r.Message.Role == "user" && handedRe.MatchString(text) {
			out.now.took = ms
		}
	}
	for _, c := range out.calls {
		out.now.open = append(out.now.open, c.text)
		if c.d.Text != "" { // the session's own bookkeeping is not what it does
			out.now.doing = c.d
		}
	}
	return out
}

// doingText: a tool call as the page shows it while it runs: the command for
// Bash, a file, a search or a page for the rest; none for Crew's and the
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
		case server == "crew":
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
	data, _ := tailFrom(path, n, 0)
	return data
}

// tailFrom: tailOf, but nothing before from, and where it starts.
func tailFrom(path string, n, from int64) ([]byte, int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, from
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil {
		from = max(from, st.Size()-n)
	}
	f.Seek(from, io.SeekStart)
	data, _ := io.ReadAll(f)
	return data, from
}

// Doings: what the busy ones do now.
func (b *Busy) Doings() map[string]DoingNow {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UnixMilli()
	out := map[string]DoingNow{}
	for n, d := range b.doing {
		if b.until[n] > now {
			out[n] = d
		}
	}
	return out
}

type ContextUse struct {
	Tokens int64 `json:"tokens"`
	Window int64 `json:"window"`
}

// SetContext keeps an agent's context fill until it reports again.
func (b *Busy) SetContext(name string, c ContextUse) {
	if c.Tokens <= 0 || c.Window <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	put(&b.ctx, name, c)
	b.changed()
}

func (b *Busy) Contexts() map[string]ContextUse {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]ContextUse, len(b.ctx))
	maps.Copy(out, b.ctx)
	return out
}

// LastContext reads a Claude Code transcript from its end: the input tokens
// of the last model response, cached or not, are the context it answered
// over. Only the tail is read, so a long transcript costs the same. A reply
// Claude Code wrote itself (a limit hit, <synthetic>) counts no tokens and
// is passed over.
func LastContext(path string) int64 {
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
			if n := r.Message.Usage.context(); n > 0 {
				return n
			}
		}
	}
	return 0
}

type busySaved struct {
	Until map[string]int64      `json:"until"`
	Ctx   map[string]ContextUse `json:"ctx"`
	Paths map[string]string     `json:"paths,omitempty"` // what a task cost is read there, the days before the restart too
	Asks  map[string]askSaved   `json:"asks,omitempty"`  // a prompt outlasts a restart: its agent still waits on it
}

// askSaved: an AskingNow as busy.json keeps it, its transcript too.
type askSaved struct {
	AskingNow
	Path string `json:"path"`
}

// Save writes under b.mu, so of two writes the later holds the later state.
func (b *Busy) Save(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.soon != nil { // this write covers it
		b.soon.Stop()
		b.soon = nil
	}
	asks := map[string]askSaved{}
	for n, a := range b.asks {
		asks[n] = askSaved{a, a.Path}
	}
	return platform.SaveJSON(path, busySaved{b.until, b.ctx, b.paths, asks})
}

// Load takes back what Save kept, and has each change written there soon
// after; what ran out meanwhile List drops, a transcript deleted meanwhile
// Load does, its agent's context with it.
func (b *Busy) Load(path string) {
	var v busySaved
	err := platform.LoadJSON(path, &v)
	maps.DeleteFunc(v.Paths, func(_, p string) bool { _, err := os.Stat(p); return err != nil })
	maps.DeleteFunc(v.Ctx, func(n string, _ ContextUse) bool { // the page is sent them all every two seconds
		return v.Paths[n] == "" && v.Until[n] <= time.Now().UnixMilli()
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	b.file = path
	if err == nil {
		b.until, b.ctx, b.paths = v.Until, v.Ctx, v.Paths
		b.asks = map[string]AskingNow{} // ReadTranscripts lets go of the ones answered meanwhile
		for n, a := range v.Asks {
			a.AskingNow.Path = a.Path
			b.asks[n] = a.AskingNow
		}
	}
}

// Set marks name busy for d, or no longer busy when d is zero.
func (b *Busy) Set(name string, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.changed()
	if d <= 0 { // its turn is over: no call of it waits
		delete(b.until, name)
		delete(b.doing, name)
		delete(b.asks, name)
		return
	}
	put(&b.until, name, time.Now().Add(d).UnixMilli())
}

// List: the names busy now, with until when.
func (b *Busy) List() map[string]int64 {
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
