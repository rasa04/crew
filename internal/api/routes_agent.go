package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// agentRoutes: agents: their names, looks and roles, what they start on, who works now, and what they cost.
func (d *Daemon) agentRoutes(mux *http.ServeMux) {
	s := d.Store
	mux.HandleFunc("GET /api/usage", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, agent.Today())
	})
	mux.HandleFunc("GET /api/spent", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, d.spent.Count(d.Store, &d.busy))
	})
	// How the page shows a name: a picture uploaded as a blob, a display name.
	mux.HandleFunc("GET /api/people", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, fold.LoadPeople(d.Dir))
	})
	mux.HandleFunc("POST /api/people", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name    string  `json:"name"`
			Avatar  *string `json:"avatar"`
			Display *string `json:"display"`
			Gender  *string `json:"gender"`
			Role    *string `json:"role"`
			Human   string  `json:"human"` // from the human's own terminal, as crew person tells: it refuses in an agent's shell
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// A local tool may be an agent: it cannot dress up as the human, nor give
		// itself a role, which rights go by; the mod sets one as an agent starts.
		// The human's own terminal sets a role as the page does.
		if !fromUI(r) {
			if q.Name == s.Owner() {
				writeErr(w, http.StatusForbidden, errors.New("the human's own look changes on the page"))
				return
			}
			// A first role goes as the agent starts (the mod sets it), not once it is at work.
			if cur := fold.LoadPeople(d.Dir)[q.Name].Role; q.Human == "" && q.Role != nil && cur != *q.Role && (cur != "" || s.Wrote(q.Name)) {
				writeErr(w, http.StatusForbidden, fmt.Errorf("%s's role changes on the page", q.Name))
				return
			}
		}
		if q.Display != nil { // SetPerson knows the names shown, not who else is in the rooms
			shown := strings.TrimSpace(*q.Display)
			who := s.NamedLike(shown)
			var err error
			switch human := slices.Contains(s.PersonNames(), who); {
			case fold.Reserved(shown):
				err = fmt.Errorf("%q is Crew's own word", shown)
			case human && q.Name != s.Owner():
				err = fmt.Errorf("%q is the human's name", shown)
			case !human && who != "" && who != q.Name:
				err = fmt.Errorf("%q is %s's name", shown, who)
			}
			if err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
		}
		m, err := fold.SetPerson(d.Dir, q.Name, q.Avatar, q.Display, q.Gender, q.Role)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, m)
	})
	// The human removes an agent — on the page, in a terminal of theirs — or the orchestrator does, its session
	// telling: no other agent removes one.
	mux.HandleFunc("POST /api/drop", takes(func(r *http.Request, q struct {
		Name    string
		Session int
	}) (any, error) {
		if !fromUI(r) && q.Session > 1 && !s.Orchestrates(q.Session) {
			return nil, status{http.StatusForbidden, fmt.Errorf("an agent is removed by the human or by %s", store.Orchestrator)}
		}
		return d.dropAgent(q.Name)
	}))
	// The MCP servers of the orchestrator's session, whose agents have their tools: how each stands, from its transcript.
	mux.HandleFunc("GET /api/mcp", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, agent.McpServers(d.busy.PathOf("orchestrator")))
	})
	// What subagents under Crew names run on, the plugins' role files' starts filled in; own: what the human set
	// on the page, which a reset takes off.
	type starts struct {
		agent.Prefs
		Own agent.Prefs `json:"own"`
	}
	withStarts := func(p agent.Prefs) starts {
		return starts{agent.WithStarts(p, append(flow.Installed().Plugins, flow.OwnStart(flow.Config())), agent.LoadHarness(d.Dir)), p}
	}
	mux.HandleFunc("GET /api/agents", func(w http.ResponseWriter, r *http.Request) {
		p, err := agent.LoadPrefs(d.Dir)
		if err != nil { // a session's mod keeps what it knew: a tool switched off stays off
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, withStarts(p))
	})
	mux.HandleFunc("POST /api/agents", takes(func(r *http.Request, q agent.Prefs) (any, error) {
		old, err := agent.LoadPrefs(d.Dir)
		if err != nil {
			return nil, err
		}
		was := withStarts(old)
		p, err := agent.SavePrefs(d.Dir, q)
		if err == nil {
			restartsSaid(s, agent.Restarts(was.Prefs, withStarts(p).Prefs))
		}
		return withStarts(p), err
	}))
	// What the orchestrator's harness offers its agents: its mod tells as its session enters Crew, the page reads it.
	mux.HandleFunc("GET /api/harness", func(w http.ResponseWriter, r *http.Request) {
		// With what each model name resolves to now, as agents' own records say: the page names the version.
		resolved, seen := agent.Models()
		writeJSON(w, struct {
			agent.Harness
			Resolved map[string]string `json:"resolved,omitempty"`
			Seen     []string          `json:"seen,omitempty"` // full ids in use of late: one newer than its name gives is offered too
		}{agent.LoadHarness(d.Dir), resolved, seen})
	})
	mux.HandleFunc("POST /api/harness", local("a session's mod reports it", takes(func(r *http.Request, q agent.Harness) (any, error) {
		return agent.SaveHarness(d.Dir, q)
	})))
	// Who works right now, for the page; a session's mod reports its agents.
	mux.HandleFunc("GET /api/busy", func(w http.ResponseWriter, r *http.Request) {
		if fromUI(r) { // a page asks only while in sight: the human is looking
			d.push.look()
		}
		d.busy.ReadTranscripts()
		at, err := strconv.ParseInt(r.URL.Query().Get("seen"), 10, 64)
		if err != nil {
			at = -1 // a page from before it told: all of them
		}
		seen, at := d.busy.SeenSince(at)
		writeJSON(w, map[string]any{"busy": d.busy.List(), "ctx": d.busy.Contexts(), "doing": d.busy.Doings(), "seen": seen, "seen_at": at, "asking": d.asking(),
			"listening": s.Listeners(), "people": peopleRev(fold.LoadPeople(d.Dir))}) // a share link gets no doing: commands stay on this device; listening: whether an orchestrator is on
	})
	// A session is about to show a permission prompt (its PermissionRequest
	// hook runs crew asking): the agent it holds up waits on the human there.
	mux.HandleFunc("POST /api/asking", local("a session's hook reports it", func(w http.ResponseWriter, r *http.Request) {
		var q struct { // the hook's input as Claude Code gives it
			TranscriptPath string         `json:"transcript_path"` // the session's own
			AgentID        string         `json:"agent_id"`        // the subagent whose call it is, if one
			ToolName       string         `json:"tool_name"`
			ToolInput      map[string]any `json:"tool_input"`
		}
		if err := readJSON(r, &q); err != nil || !strings.HasSuffix(q.TranscriptPath, ".jsonl") {
			writeErr(w, http.StatusBadRequest, errors.New("a PermissionRequest hook's input, with its transcript_path"))
			return
		}
		path := q.TranscriptPath
		if q.AgentID != "" {
			path = agent.SubagentPath(path, q.AgentID)
		}
		if n := d.busy.AskerOf(q.TranscriptPath, q.AgentID, s.LocalAgent); n != "" {
			at := time.Now().UnixMilli()
			d.busy.SetAsking(n, agent.AskingNow{Text: agent.PromptText(q.ToolName, q.ToolInput), Host: d.busy.NameAt(q.TranscriptPath), At: at, Path: path})
			d.push.asking(n, at, func() bool {
				d.busy.ReadTranscripts() // no page in sight has them read
				return d.asking()[n].At == at
			})
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/busy", local("an agent's session reports it", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name       string
			For        int64  // seconds; 0 ends it
			Tokens     int64  // its context now, when the session knows it
			Transcript string // its transcript: what it does and has seen, and its context if not given
			Window     int64  // what the context is measured against
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if !s.LocalAgent(q.Name) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%q is not an agent of this device", q.Name))
			return
		}
		d.busy.Set(q.Name, time.Duration(q.For)*time.Second)
		if strings.HasSuffix(q.Transcript, ".jsonl") {
			d.busy.SetTranscript(q.Name, q.Transcript)
			if q.Tokens == 0 {
				q.Tokens = agent.LastContext(q.Transcript)
			}
		}
		d.busy.SetContext(q.Name, agent.ContextUse{Tokens: q.Tokens, Window: q.Window})
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/join", local("agents join over the local socket", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name    string
			Rooms   []string
			Session int    // the joining session's process: a name another session listens for is refused
			Config  string // its harness's config folder when not the default one (CLAUDE_CONFIG_DIR)
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if q.Session != 0 && s.HeldElsewhere(q.Name, q.Session) {
			writeErr(w, http.StatusConflict, fmt.Errorf("%s is taken by another session on this device: this session is not %s; do not join it, carry on without that name", q.Name, q.Name))
			return
		}
		// For now a session joins only as the orchestrator; the names of its
		// agents it joins itself. A join that tells no session (a terminal's
		// crew join) is the human's.
		if q.Session > 1 && q.Name != store.Orchestrator && !s.Orchestrates(q.Session) {
			writeErr(w, http.StatusForbidden, fmt.Errorf("%s: for now a session joins Crew only as %s, and the orchestrator joins the names of the agents it starts; do not join, carry on without Crew", q.Name, store.Orchestrator))
			return
		}
		pub, err := s.Join(q.Name)
		if err == nil {
			err = s.Enter(q.Name, q.Rooms)
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if q.Name == store.Orchestrator && q.Session > 1 {
			s.Orchestrate(q.Session, q.Config)
		}
		p, err := agent.Christen(d.Dir, q.Name)
		if err != nil {
			log.Printf("%s: %v", q.Name, err) // a face drawn without it is no reason to refuse the join
		}
		writeJSON(w, map[string]any{"name": q.Name, "pub": pub, "pos": s.Resume(q.Name), "gender": p.Gender, "display": p.Display})
	}))
	// A session leaves Crew: the names it joined stop listening here.
	mux.HandleFunc("POST /api/unlisten", local("agents leave over the local socket", takes(func(r *http.Request, q struct{ Names []string }) (any, error) {
		for _, n := range q.Names {
			if err := s.Unlisten(n); err != nil {
				return nil, err
			}
		}
		return map[string]bool{"ok": true}, nil
	})))
	// A name for an agent about to join, the handle spelled from it.
	mux.HandleFunc("POST /api/name", local("agents are named over the local socket", func(w http.ResponseWriter, r *http.Request) {
		// An idle agent first, for Crew's own agent alone (a plugin's role is set as its agent starts, which a
		// name that has written refuses): one of this device not at work, not asking, not in Crew, in no room
		// not put away, no loop still reporting to it, not the orchestrator. What came for it before is not
		// replayed to the new task. Else a new name.
		var q struct{ Role string }
		readJSON(r, &q)
		listening, busy, asking, rooms, loops := s.Listeners(), d.busy.List(), d.asking(), s.Rooms(), d.loops.List()
		open := map[string]bool{}
		for _, r := range rooms {
			open[r.Name] = !r.Archived
		}
		joined := s.InRooms(open)
		idle := func(n string) bool {
			_, on := busy[n]
			_, asks := asking[n]
			in, here := joined[n]
			return n != store.Orchestrator && here && !in && !on && !asks && !slices.Contains(listening, n) &&
				!slices.ContainsFunc(loops, func(lp loop.Loop) bool { return slices.Contains(lp.To, n) })
		}
		if q.Role == "" || q.Role == "default" {
			if h, p := agent.Reuse(d.Dir, idle); h != "" {
				s.Forget(h)
				writeJSON(w, map[string]string{"name": h, "display": p.Display, "gender": p.Gender})
				return
			}
		}
		h, p, err := agent.NewAgent(d.Dir, s.Known)
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"name": h, "display": p.Display, "gender": p.Gender})
	}))
}

// asking: who waits on a permission prompt now. One whose session has not listened for a minute is left out: its
// terminal was closed on the prompt, and no result will come to end it. A session that is back shows it again.
func (d *Daemon) asking() map[string]agent.AskingNow {
	out, on, now := d.busy.Asking(), d.Store.Listeners(), time.Now()
	d.heard.Lock()
	defer d.heard.Unlock()
	was := d.heard.at
	d.heard.at = map[string]time.Time{}
	for n, a := range out {
		if a.Host == "" { // not told whose session it is
			continue
		}
		at, ok := was[a.Host]
		if !ok || slices.Contains(on, a.Host) {
			at = now
		}
		if d.heard.at[a.Host] = at; now.Sub(at) > time.Minute {
			delete(out, n)
		}
	}
	return out
}

// restartsSaid tells the orchestrator, in the room it answers for, that agents of some roles start otherwise now:
// a running agent keeps what it started with, so it restarts them between their steps. Nothing changed, or no
// room of the orchestrator's: nothing said.
func restartsSaid(s *store.Store, changed []string) {
	if len(changed) == 0 {
		return
	}
	tellOrchestrator(s, "агенты стартуют иначе:\n- "+strings.Join(changed, "\n- ")+"\nЗапущенные держат прежнее. Перезапусти агентов этих ролей между их шагами: останови и запусти снова с журналом.")
}

// alarmsSaid tells the orchestrator what the daemon found broken (platform.Alarm): it goes on without it, and nobody
// would know. Its session tells the human.
func alarmsSaid(s *store.Store) {
	if a := platform.Alarms(); len(a) > 0 && !tellOrchestrator(s, "Crew нашёл сломанное и работает без него:\n- "+strings.Join(a, "\n- ")+"\nСкажи человеку: битый файл отложен рядом, с .bad или .broken, а упавшее - дефект самого Crew.") {
		platform.Untold(a)
	}
}

// tellOrchestrator: a message from the human's side in the room the orchestrator answers for, the pipeline's first;
// never one of another person's, whose card says of itself what its host likes. False: there is no such room yet, or
// nobody has joined as the orchestrator, as when its key is gone.
func tellOrchestrator(s *store.Store, text string) bool {
	var at string
	for _, r := range s.Rooms() {
		if r.Responsible == "orchestrator" && r.Host == "" && !r.Archived && (at == "" || r.Pipeline != "") {
			at = r.Name
		}
	}
	if at == "" || !s.Known("orchestrator") {
		return false
	}
	body, _ := json.Marshal(fold.MsgBody{Text: "@orchestrator " + text, To: []string{"orchestrator"}})
	if _, err := s.Post(store.PostReq{Room: at, Kind: "msg", Body: body}); err != nil {
		log.Printf("crew: telling the orchestrator: %v", err)
	}
	return true
}

// dropAgent: an agent out of every room and out of Crew, its name and look gone; not one at work.
func (d *Daemon) dropAgent(name string) (map[string]fold.Person, error) {
	if _, on := d.busy.List()[name]; on {
		return nil, status{http.StatusConflict, fmt.Errorf("%s is at work: remove it once it is done", name)}
	}
	if err := d.Store.Drop(name); err != nil {
		return nil, err
	}
	var mute []string
	for _, lp := range d.loops.List() {
		if slices.Contains(lp.To, name) && !slices.ContainsFunc(lp.To, func(n string) bool { return !d.Store.Removed(n) }) {
			mute = append(mute, lp.Name+" ("+lp.Room+")")
		}
	}
	if slices.Sort(mute); len(mute) > 0 {
		tellOrchestrator(d.Store, name+" удалён, а лупы говорят только ему, и их отчёты больше никого не будят: "+strings.Join(mute, ", ")+". Останови (crew loop stop) или заведи заново с --to другому.")
	}
	empty := ""
	return fold.SetPerson(d.Dir, name, &empty, &empty, &empty, &empty)
}

// peopleRev moves when what a page is given of the people does: it polls busy, and reads them again then.
func peopleRev(people map[string]fold.Person) uint32 {
	b, _ := json.Marshal(people)
	return crc32.ChecksumIEEE(b)
}
