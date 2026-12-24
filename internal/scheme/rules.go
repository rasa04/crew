package scheme

import (
	"cmp"
	"encoding/json"
	"github.com/rasa04/crew/internal/flow"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// walk gathers the rules section: rule files as reached, the files their
// links point at, and the skills installed, by name.
type walk struct {
	Section
	root, home string
	claude     string // the orchestrator's Claude Code config folder: its md, memory, settings, plugins and skills
	projects   []string
	plugins    map[string]string   // a plugin's agents folder → the plugin
	own        map[string][]string // each harness's own rules, by its name: the orchestrator's session gets its harness's
	l          Live
	links      []link
	targets    map[string]bool // where links point
	skills     map[string]skill
	pathRe     *regexp.Regexp
}

type link struct{ target, node string }

type skill struct{ path, sub string }

// rules: the rule files Claude Code loads for a session under root (Crew's
// folder, the orchestrator's), the roles' agents they stack into — its own
// and its context plugins' — and what those agents open by their texts. The
// projects' folders are where agents work: their repositories run a plugin's
// git hook, and paths in them read short.
func rules(root string, projects []string, home string, l Live) Section {
	at := locate(root, home, l)
	root, home, claude := at.root, at.home, at.claude
	w := &walk{
		Section: newSection("rules", "Правила агентов", "", map[string]string{
			"loads": "в контексте с начала",
			"link":  "симлинк",
			"use":   "открывает по ходу",
			"part":  "приносит",
		}),
		root: root, projects: projects, home: home, claude: claude, plugins: at.plugins, l: l, targets: map[string]bool{}, own: map[string][]string{}, skills: installed(root, claude),
		pathRe: regexp.MustCompile(`(?:~|\$HOME|` + regexp.QuoteMeta(home) + `)(/[^\s` + "`" + `'"()<>«»,;*\[\]{}|]*)`),
	}
	// The orchestrator's harness alone: its md is what Crew knows of it, not other harnesses, nor where a link leads.
	for _, h := range harnesses(home, claude) {
		if h.name != at.harness {
			continue
		}
		if id := w.file(h.path, "file"); id != "" {
			n := w.byID[id]
			n.Harness, n.Sub = true, h.name
			w.own[h.name] = append(w.own[h.name], id)
			w.links = slices.DeleteFunc(w.links, func(k link) bool { return k.node == id })
		}
	}
	global := ""
	if c := w.own[at.harness]; len(c) > 0 {
		global = c[len(c)-1]
	}
	claudeMD, agentsMD := w.file(filepath.Join(root, "CLAUDE.md"), "file"), w.file(filepath.Join(root, "AGENTS.md"), "file")
	project := []string{cmp.Or(claudeMD, agentsMD)} // with no CLAUDE.md, Claude Code reads AGENTS.md
	base := cmp.Or(project[0], global)
	if at.harness == "Claude Code" {
		w.beside(base)
	}

	taken := map[string]bool{} // the skills roles preload or name, by their files: the orchestrator hands those out
	seen := map[string]bool{}
	for _, dir := range append([]string{filepath.Join(root, ".claude", "agents"), filepath.Join(claude, "agents")}, slices.Sorted(maps.Keys(w.plugins))...) {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if p := filepath.Join(dir, e.Name()); filepath.Ext(p) == ".md" && !seen[resolved(p)] {
				seen[resolved(p)] = true
				w.role(p, base, taken)
			}
		}
	}
	w.inherit()
	if l.Known != nil && l.Known("orchestrator") {
		const o = "agent:orchestrator"
		own := w.own[at.harness]
		w.add(Node{ID: o, Title: "orchestrator", Type: "agent", Crew: []string{"orchestrator"}}) // its harness's own md stands apart, an instruction over it
		switch at.harness {
		case "Codex": // whatever stands beside it
			project = []string{agentsMD}
		case "Beholder":
			project = []string{agentsMD, claudeMD}
		}
		for _, p := range project {
			w.link(p, o, "", "")
		}
		for _, c := range own {
			w.link(c, o, "", "")
		}
		if at.harness == "Claude Code" { // no other harness reads its settings or its memory
			w.link(w.file(filepath.Join(root, ".claude", "settings.json"), "config"), o, "enables", "") // the settings of its folder set its session up: rights, environment
			w.dir(o, filepath.Join(claude, "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(root, "-"), "memory"), "")
		}
		for _, p := range project {
			b, _ := os.ReadFile(p)
			for _, n := range w.named(string(b)) {
				for _, plugin := range append([]string{""}, slices.Sorted(maps.Values(w.plugins))...) { // each Crew plugin brings a crew-context, and the orchestrator loads every one
					if k := w.ofPlugin(plugin, n); !taken[w.skills[k].path] {
						w.link(o, w.skill(k), "calls", "")
					}
				}
			}
		}
	}
	w.contexts()
	w.crewOwn()
	w.linkTargets()
	return w.Section
}

// beside: what else Claude Code reads into every session under root, over base: the folders of rules, the project's
// file in .claude, the local one, and all of these of the folders above.
// ponytail: a rule for some paths alone (paths: in its frontmatter), read as they are opened, is left out.
func (w *walk) beside(base string) {
	had := map[string]bool{resolved(base): true}
	for _, id := range w.own["Claude Code"] {
		had[resolved(id)] = true
	}
	dirs, files := []string{filepath.Join(w.claude, "rules")}, []string{}
	for d, up := "", w.root; d != up; up = filepath.Dir(d) {
		d = up
		dirs = append(dirs, filepath.Join(d, ".claude", "rules"))
		files = append(files, filepath.Join(d, "CLAUDE.md"), filepath.Join(d, ".claude", "CLAUDE.md"), filepath.Join(d, "CLAUDE.local.md"))
	}
	for _, p := range files {
		if !had[resolved(p)] {
			had[resolved(p)] = true
			w.link(w.file(p, "file"), base, "import", "")
		}
	}
	for _, dir := range dirs {
		if had[resolved(dir)] {
			continue
		}
		had[resolved(dir)] = true
		n, size := 0, int64(0)
		filepath.WalkDir(resolved(dir), func(p string, e fs.DirEntry, err error) error {
			if err != nil || filepath.Ext(p) != ".md" {
				return nil
			}
			if b, err := os.ReadFile(p); err == nil && !pathsRe.Match(b) {
				n, size = n+1, size+int64(len(b))
			}
			return nil
		})
		if n > 0 {
			w.add(Node{ID: dir, Title: w.title(dir, true), Type: "file", Sub: join(plural(n, "файл", "файла", "файлов"), kb(size))})
			w.link(dir, base, "import", "")
		}
	}
}

// file: a rule file's node, with the files it imports; "" if there is none.
func (w *walk) file(p, typ string) string {
	p = filepath.Clean(p)
	if w.byID[p] != nil {
		return p
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return ""
	}
	w.add(Node{ID: p, Title: w.title(p, false), Type: typ, Size: kb(fi.Size())})
	if r := resolved(p); r != p {
		w.targets[r] = true
		w.links = append(w.links, link{r, p})
	}
	if filepath.Ext(p) != ".md" {
		return p
	}
	b, _ := os.ReadFile(p)
	for _, f := range strings.Fields(codeRe.ReplaceAllString(string(b), " ` ")) { // @path outside code: Claude Code reads that file in with this one
		imp, ok := strings.CutPrefix(f, "@")
		if !ok || imp == "" {
			continue
		}
		if imp = w.expand(imp); !filepath.IsAbs(imp) {
			imp = filepath.Join(filepath.Dir(p), imp)
		}
		w.link(w.file(imp, "file"), p, "import", "")
	}
	return p
}

// role: a role file under the rules it stacks on and its preloaded skills,
// its agent under it, and what its texts send that agent to open.
func (w *walk) role(p, base string, taken map[string]bool) {
	plugin := w.plugins[filepath.Dir(p)]
	role, crewRole := strings.CutPrefix(strings.TrimSuffix(filepath.Base(p), ".md"), "crew-agent-")
	name := role
	if had := w.byID["agent:"+role]; had != nil && plugin != "" {
		name = plugin + ":" + role // another agent than the one of that name, as Claude Code tells them apart
	} else if had != nil && filepath.Base(had.role) == filepath.Base(p) {
		return // the user's, the project has its own: Claude Code reads that alone
	}
	b, err := os.ReadFile(p)
	id := w.file(p, "file")
	if err != nil || id == "" {
		return
	}
	if plugin != "" { // a plugin's copy in Claude Code's cache: told by the plugin
		w.byID[id].Title = plugin + "/agents/" + filepath.Base(p)
	}
	preload, omit := front(string(b))
	if omit { // omitClaudeMd: the role starts from its own text
		base = ""
	}
	a := Node{ID: "agent:" + name, Title: name, Type: "agent", role: id}
	if crewRole {
		if a.Crew = w.fixed(role); a.Crew == nil {
			a.Role = role
		}
	}
	w.add(a)
	w.link(id, a.ID, "", "")
	text := string(b)
	under := base
	for i, sk := range preload {
		sk = w.ofPlugin(plugin, sk)
		preload[i] = sk
		s, ok := w.skills[sk]
		taken[s.path] = true
		if !ok {
			warn(w.byID[id], "скилл "+sk+" не найден")
			continue
		}
		sid := w.skill(sk)
		w.link(base, sid, "", "")
		w.link(sid, id, "", "")
		under = ""
		sb, _ := os.ReadFile(s.path)
		text += "\n" + string(sb)
	}
	w.link(under, id, "", "")
	w.opens(a.ID, text, plugin, func(n string) bool { return slices.Contains(preload, n) }, taken)
}

// ofPlugin: the name a skill goes by for an agent of that plugin: its plugin's own, before another's of the same name.
func (w *walk) ofPlugin(plugin, name string) string {
	if q := plugin + ":" + name; w.skills[name].sub != "" && w.skills[q].path != "" {
		return q
	}
	return name
}

// opens: what an agent's text sends it to — the skills it names but has
// preloaded (taken: named by a role), and the notes it opens; plugin: whose text it is.
func (w *walk) opens(a, text, plugin string, preloaded func(string) bool, taken map[string]bool) {
	for _, n := range w.named(text) {
		if n = w.ofPlugin(plugin, n); !preloaded(n) {
			taken[w.skills[n].path] = true
			w.link(a, w.skill(n), "calls", "")
		}
	}
	for _, m := range w.pathRe.FindAllStringSubmatch(text, -1) {
		ref := filepath.Clean(w.home + strings.TrimRight(m[1], ".:"))
		dir, file := ref, ""
		if fi, err := os.Stat(ref); err != nil {
			continue
		} else if !fi.IsDir() {
			if filepath.Ext(ref) != ".md" {
				continue
			}
			dir, file = filepath.Dir(ref), filepath.Base(ref)
		}
		if within(w.root, dir) || dir == w.home {
			continue // the root or above it: no one dir of notes
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil || slices.ContainsFunc(w.projects, func(p string) bool { p = resolved(p); return p != w.root && within(dir, p) }) {
			continue // a repository, or in a projects' folder (not Crew's): where an agent works, its rules drawn with the projects, no notes
		}
		if slices.ContainsFunc(slices.Collect(maps.Values(w.skills)), func(k skill) bool { return resolved(filepath.Dir(k.path)) == resolved(dir) }) {
			continue // a skill's own folder, named in its text: no notes of the agent's
		}
		if n := w.dir(a, dir, file); n != nil && !within(dir, w.root) {
			warn(n, "правило вне репозитория")
		}
	}
}

// inherit: a Crew role's agents are Crew's agent, the default one, with a task of their own: they stand under it, and
// what its role loads and it opens is theirs through it. The skills their texts name are its too: a harness's skill is
// any agent's, a task only picks it.
func (w *walk) inherit() {
	const base = "agent:default"
	role := map[string]string{} // an agent → its role file
	for _, n := range w.Nodes {
		if n.Type == "agent" && n.role != "" {
			role[n.ID] = n.role
		}
	}
	if role[base] == "" {
		return
	}
	of := map[string]string{} // a derived agent, or its role file → the base's
	for a, f := range role {
		if n := w.byID[a]; a != base && (n.Role != "" || n.Crew != nil) {
			of[a], of[f] = base, role[base]
		}
	}
	has := map[[3]string]bool{}
	for _, e := range w.Edges {
		has[[3]string{e.From, e.To, e.Kind}] = true
	}
	var kept, moved []*Edge
	for _, e := range w.Edges {
		switch b, from := of[e.From]; {
		case from && has[[3]string{b, e.To, e.Kind}], e.Kind == "" && of[e.To] != "" && has[[3]string{e.From, of[e.To], ""}]: // inherited: the plugin still brings each role
		case from && e.Kind == "calls" && w.byID[e.To].Type == "skill":
			moved = append(moved, e)
		default:
			kept = append(kept, e)
		}
	}
	w.Edges = kept
	for _, e := range moved {
		w.link(base, e.To, e.Kind, e.Label)
	}
	for _, a := range slices.Sorted(maps.Keys(of)) {
		if w.byID[a].Type == "agent" {
			w.link(base, a, "inherits", "")
		}
	}
}

// fixed: a role's agents when they are a set — the members of that role in
// the pipeline rooms its agents are responsible of; nil for any other role.
func (w *walk) fixed(role string) []string {
	var out []string
	for _, m := range w.l.Pipeline {
		if len(m) == 0 || w.l.Roles[m[0]] != role {
			continue
		}
		for _, n := range m {
			if w.l.Roles[n] == role && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out
}

// skill: an installed skill's node by its name.
func (w *walk) skill(name string) string {
	s, ok := w.skills[name]
	if !ok {
		return ""
	}
	id := w.file(s.path, "skill")
	if n := w.byID[id]; n != nil {
		n.Title, n.Sub = name[strings.LastIndex(name, ":")+1:], s.sub
	}
	return id
}

// dir: a directory an agent opens files in, with its files' count and size.
func (w *walk) dir(from, p, file string) *Node {
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		return nil
	}
	n := w.byID[p]
	if n == nil {
		st := dirStat(p, false)
		n = w.add(Node{ID: p, Title: w.title(p, true), Type: "data", Size: st.size()})
		if st.big > 0 {
			warn(n, plural(st.big, "файл", "файла", "файлов")+" больше 16 КБ")
		}
	}
	w.link(from, p, "reads", file)
	return n
}

// linkTargets draws the files links point at above them; a file drawn
// already (a rule file of root's) is its own.
func (w *walk) linkTargets() {
	skill := func(l link) bool { n := w.byID[l.node]; return n != nil && n.Type == "skill" }
	for _, l := range w.links {
		if skill(l) { // a skill is a name, not a file: it shows where it really lives, no box of its file
			n := w.byID[l.node]
			if !strings.Contains(n.Title, "/") {
				n.Title = tilde(filepath.Dir(l.target), w.home) + "/" + n.Title
			}
			continue
		}
		if fi, err := os.Stat(l.target); err == nil {
			w.add(Node{ID: l.target, Title: w.title(l.target, false), Type: "file", Size: kb(fi.Size())})
		}
		w.link(l.target, l.node, "symlink", "")
	}
}

// named: the installed skills a text names in backquotes on a line that
// speaks of a skill: «скиллом `stand-reload`».
// ponytail: a skill named on a line without the word is missed; a word list if it bites.
func (w *walk) named(text string) []string {
	var out []string
	for line := range strings.Lines(text) {
		if low := strings.ToLower(line); !strings.Contains(low, "skill") && !strings.Contains(low, "скилл") {
			continue
		}
		for _, m := range tickRe.FindAllStringSubmatch(line, -1) {
			if _, ok := w.skills[m[1]]; ok && !slices.Contains(out, m[1]) {
				out = append(out, m[1])
			}
		}
	}
	return out
}

var (
	tickRe  = regexp.MustCompile("`([A-Za-z0-9_:-]+)`")
	pathsRe = regexp.MustCompile(`\A---\r?\n(?:[^-].*\n)*?paths:`)
	codeRe  = regexp.MustCompile("(?s)```.*?```|`[^`\n]*`") // markdown's code, a block or a word
)

// orchestratorHarness: the harness the orchestrator's session runs in, by the command of its process Crew keeps,
// Claude Code when nothing says; and that session's config folder, "" for the default one.
func orchestratorHarness(data string) (string, string) {
	o := parsed[struct{ Comm, Config string }](filepath.Join(data, "orchestrator.json"))
	switch c := strings.ToLower(filepath.Base(o.Comm)); {
	case strings.Contains(c, "codex"):
		return "Codex", o.Config
	case strings.Contains(c, "beholder"):
		return "Beholder", o.Config
	}
	return "Claude Code", o.Config
}

// place: where a scheme's rules are, found once by locate and read by all that draws them: two parts of the scheme
// that find a folder each their own way draw one structure as two.
type place struct {
	root, home string            // Crew's folder, the user's home, resolved
	harness    string            // the harness the orchestrator's session runs in
	claude     string            // that session's Claude Code config folder: its md, memory, settings, plugins, skills
	plugins    map[string]string // the Crew plugins — installed there for root alone — by their agents folders
}

func locate(root, home string, l Live) place {
	root, home = resolved(root), resolved(home)
	harness, config := orchestratorHarness(l.Dir)
	claude := cmp.Or(config, filepath.Join(home, ".claude"))
	return place{root, home, harness, claude, pluginAgents(root, claude)}
}

// harnesses: the rule files each harness on this device reads in every
// session: Claude Code's managed policy and the user's, Codex's (its
// override first), Beholder's; on macOS, Linux and Windows alike. claude:
// the orchestrator's Claude Code config folder.
func harnesses(home, claude string) []struct{ path, name string } {
	codex := cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
	codexMD := filepath.Join(codex, "AGENTS.override.md")
	if _, err := os.Stat(codexMD); err != nil {
		codexMD = filepath.Join(codex, "AGENTS.md")
	}
	policy := map[string]string{
		"darwin":  "/Library/Application Support/ClaudeCode/CLAUDE.md",
		"linux":   "/etc/claude-code/CLAUDE.md",
		"windows": filepath.Join(cmp.Or(os.Getenv("ProgramFiles"), `C:\Program Files`), "ClaudeCode", "CLAUDE.md"),
	}[runtime.GOOS]
	return []struct{ path, name string }{
		{policy, "Claude Code"}, {filepath.Join(claude, "CLAUDE.md"), "Claude Code"},
		{codexMD, "Codex"},
		{filepath.Join(home, ".agents", "AGENTS.md"), "Beholder"},
	}
}

// contexts: each Crew plugin — a plugin installed for root alone — over
// what it brings: a role's agent (the role stands with it), a skill.
func (w *walk) contexts() {
	for _, dir := range slices.Sorted(maps.Keys(w.plugins)) { // one order every time: the page draws anew a scheme that changed
		name, home := w.plugins[dir], filepath.Dir(dir)
		id := "plugin:" + name
		v := parsed[struct{ Version string }](filepath.Join(home, ".claude-plugin", "plugin.json"))
		for _, n := range w.Nodes {
			if n.ID != id && within(n.ID, home) {
				w.add(Node{ID: id, Title: name, Type: "plugin", Sub: v.Version})
				to := n.ID
				for _, e := range w.Edges {
					if a := w.byID[e.To]; e.From == n.ID && e.Kind == "" && a != nil && a.Type == "agent" {
						to = e.To
					}
				}
				w.link(id, to, "provides", "")
			}
		}
		if w.byID[id] == nil {
			continue
		}
		w.tools(id, name, home)
		for _, f := range []string{"settings.json", "settings.local.json"} { // the settings that switch it on
			p := filepath.Join(w.root, ".claude", f)
			for key, on := range parsed[struct{ EnabledPlugins map[string]bool }](p).EnabledPlugins {
				if on && strings.HasPrefix(key, name+"@") {
					w.link(w.file(p, "config"), id, "enables", "")
				}
			}
		}
	}
}

// tools: what a Crew plugin brings besides roles and skills, under it: its
// flow, its commands (installed or not), its git hooks (in which
// repositories) and the loops that run its commands.
func (w *walk) tools(id, name, home string) {
	if b, err := os.ReadFile(filepath.Join(home, flow.File)); err == nil {
		var f flow.Flow
		bad := json.Unmarshal(b, &f) != nil
		p := filepath.Join(home, flow.File)
		n := w.add(Node{ID: p, Title: name + "/" + flow.File, Type: "config", Sub: join(plural(len(f.Track), "шаг", "шага", "шагов"), plural(len(f.Pipeline), "пайплайн-комната", "пайплайн-комнаты", "пайплайн-комнат"))})
		if bad { // flow.Load leaves such a plugin out, and says nothing
			warn(n, "не читается, Crew живёт без него")
		}
		w.link(id, p, "provides", "")
		// What it adds to Crew's agent, one box listing them under the flow that names them: through the flow in the
		// agent's context from the start, and what they open.
		var rels []string
		var text string
		var size int64
		for _, rel := range f.Agent {
			if b, err := os.ReadFile(filepath.Join(home, rel)); err == nil {
				rels, text, size = append(rels, filepath.ToSlash(rel)), text+"\n"+string(b), size+int64(len(b))
			} else { // crew rules names it to the agent all the same
				warn(n, "нет файла "+filepath.ToSlash(rel))
			}
		}
		if len(rels) > 0 && w.byID["agent:default"] != nil {
			dir := path.Dir(rels[0])
			for _, r := range rels {
				for dir != "." && !strings.HasPrefix(r, dir+"/") {
					dir = path.Dir(dir)
				}
			}
			names := make([]string, len(rels))
			for i, r := range rels {
				names[i] = strings.TrimSuffix(strings.TrimPrefix(r, dir+"/"), ".md")
			}
			title, at := name+"/"+dir+"/", filepath.Join(home, dir)
			if dir == "." {
				title, at = name+"/", home
			}
			w.add(Node{ID: at, Title: title + strings.Join(names, ", "), Type: "file", Sub: join(plural(len(rels), "файл", "файла", "файлов"), kb(size))})
			w.link(p, at, "", "")
			w.link(p, "agent:default", "", "")
			w.opens("agent:default", text, name, func(n string) bool { // into its role
				return slices.ContainsFunc(w.Edges, func(e *Edge) bool {
					return e.From == w.skill(n) && slices.ContainsFunc(w.Edges, func(r *Edge) bool { return r.From == e.To && r.To == "agent:default" && r.Kind == "" })
				})
			}, map[string]bool{})
		}
	}
	loops := parsed[[]struct{ Cmd []string }](filepath.Join(w.l.Dir, "loops.json"))
	cmds, _ := os.ReadDir(filepath.Join(home, "cmd"))
	for _, c := range cmds {
		if !c.IsDir() {
			continue
		}
		cid := "cmd:" + c.Name()
		n := w.add(Node{ID: cid, Title: c.Name(), Type: "command"})
		if bin, err := exec.LookPath(c.Name()); err == nil {
			n.Sub = tilde(bin, w.home)
		} else {
			warn(n, "не установлена")
		}
		w.link(id, cid, "provides", "")
		k := 0
		for _, lp := range loops {
			if len(lp.Cmd) > 0 && strings.TrimSuffix(filepath.Base(lp.Cmd[0]), ".exe") == c.Name() {
				k++
			}
		}
		if k > 0 {
			w.add(Node{ID: "loops:" + c.Name(), Title: "лупы", Type: "data", Sub: plural(k, "луп", "лупа", "лупов")})
			w.link(cid, "loops:"+c.Name(), "calls", "") // the plugin's command works in Crew's loops: Crew runs them, the plugin only turns to them
		}
	}
	hooks, _ := os.ReadDir(filepath.Join(home, "hooks"))
	for _, h := range hooks {
		if h.IsDir() || filepath.Ext(h.Name()) != "" { // hooks.json and a mod's modules are Claude Code's, not git's
			continue
		}
		p := filepath.Join(home, "hooks", h.Name())
		text, _ := os.ReadFile(p)
		var in []string // the repositories whose git runs it: their hook is this plugin's, linked or copied
		for _, d := range w.projects {
			ents, _ := os.ReadDir(d)
			for _, e := range ents {
				hp := filepath.Join(d, e.Name(), ".git", "hooks", h.Name())
				b, _ := os.ReadFile(hp) // a link to the plugin's file, or a copy of it
				if strings.HasSuffix(filepath.ToSlash(resolved(hp)), "/"+name+"/hooks/"+h.Name()) || len(b) > 0 && string(b) == string(text) {
					in = append(in, e.Name())
				}
			}
		}
		where := strings.Join(in, ", ")
		if len(in) > 3 {
			where = plural(len(in), "репозиторий", "репозитория", "репозиториев")
		}
		n := w.add(Node{ID: p, Title: name + "/hooks/" + h.Name(), Type: "command", Sub: where})
		if len(in) == 0 {
			warn(n, "ни в одном репозитории")
		}
		w.link(id, p, "provides", "")
		for _, c := range cmds {
			if c.IsDir() && strings.Contains(string(text), c.Name()) {
				w.link(p, "cmd:"+c.Name(), "calls", "")
			}
		}
	}
}

// crewOwn: Crew's mod for the harness — a plugin of Crew's folder's
// marketplace, no Crew plugin — over its module; and the skill crew, which
// the orchestrator runs Crew by.
func (w *walk) crewOwn() {
	var m struct {
		Plugins []struct{ Name, Source string }
	}
	if b, err := os.ReadFile(filepath.Join(w.root, ".claude-plugin", "marketplace.json")); err != nil || json.Unmarshal(b, &m) != nil {
		return
	}
	for _, p := range m.Plugins {
		src := filepath.Join(w.root, p.Source)
		id := "plugin:" + p.Name
		w.add(Node{ID: id, Title: w.title(src, true), Type: "mod", Sub: parsed[struct{ Version string }](filepath.Join(src, ".claude-plugin", "plugin.json")).Version})
		for _, mod := range parsed[struct{ Modules []string }](filepath.Join(src, "hooks", "hooks.json")).Modules {
			f := filepath.Join(src, "hooks", mod)
			if fi, err := os.Stat(f); err == nil {
				w.add(Node{ID: f, Title: w.title(f, false), Type: "command", Size: kb(fi.Size())})
				w.link(id, f, "provides", "")
			}
		}
	}
	if s := w.skill("crew"); s != "" && w.byID["agent:orchestrator"] != nil {
		w.link("agent:orchestrator", s, "calls", "")
	}
	// Claude Code's user settings, read in every session, lead to the
	// plugins drawn here that they switch on: they stand with the harnesses.
	p := filepath.Join(w.claude, "settings.json")
	set := parsed[struct{ EnabledPlugins map[string]bool }](p)
	for _, key := range slices.Sorted(maps.Keys(set.EnabledPlugins)) {
		name, _, _ := strings.Cut(key, "@")
		if id := "plugin:" + name; set.EnabledPlugins[key] && w.byID[id] != nil {
			if w.byID[p] == nil {
				w.add(Node{ID: p, Title: w.title(p, false), Type: "config", Sub: "Claude Code", Harness: true})
			}
			w.link(p, id, "enables", "") // they switch Crew's mod on
		}
	}
}

// pluginAgents: the agents folders of the plugins installed for root alone
// (its project or local scope), a context plugin's roles, each to its plugin;
// claude: the Claude Code config folder that installed them.
func pluginAgents(root, claude string) map[string]string {
	inst := parsed[struct {
		Plugins map[string][]struct{ Scope, ProjectPath, InstallPath string }
	}](filepath.Join(claude, "plugins", "installed_plugins.json"))
	out := map[string]string{}
	for key, list := range inst.Plugins {
		for _, i := range list {
			if i.Scope != "user" && resolved(i.ProjectPath) == root {
				out[filepath.Join(resolved(i.InstallPath), "agents")], _, _ = strings.Cut(key, "@") // where it is linked from says nothing: its md would stand beside its agent as an original
			}
		}
	}
	return out
}

// installed: the skills a session under root finds: the project's, the
// user's, and the plugins' Claude Code installed, the first of a name winning,
// a plugin's by <plugin>:<name> as well; claude: that Claude Code's config folder.
func installed(root, claude string) map[string]skill {
	out := map[string]skill{}
	put := func(name, path, sub string) {
		if _, ok := out[name]; !ok {
			if _, err := os.Stat(path); err == nil {
				out[name] = skill{path, sub}
			}
		}
	}
	for _, d := range []string{filepath.Join(root, ".claude", "skills"), filepath.Join(claude, "skills")} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			p := filepath.Join(d, e.Name())
			put(e.Name(), filepath.Join(p, "SKILL.md"), "")
		}
	}
	inst := parsed[struct {
		Plugins map[string][]struct{ ProjectPath, InstallPath string }
	}](filepath.Join(claude, "plugins", "installed_plugins.json"))
	for _, key := range slices.Sorted(maps.Keys(inst.Plugins)) {
		plugin, market, _ := strings.Cut(key, "@")
		for _, i := range inst.Plugins[key] {
			if i.ProjectPath != "" && resolved(i.ProjectPath) != root { // another folder's
				continue
			}
			at := resolved(i.InstallPath) // a cache: where it is linked from says nothing
			put(plugin, filepath.Join(at, "SKILL.md"), market)
			put(plugin+":"+plugin, filepath.Join(at, "SKILL.md"), market)
			subs, _ := filepath.Glob(filepath.Join(at, "skills", "*", "SKILL.md"))
			for _, s := range subs {
				name := filepath.Base(filepath.Dir(s))
				put(name, s, market)
				put(plugin+":"+name, s, market)
			}
		}
	}
	return out
}

// front: a role's frontmatter: the skills it preloads and omitClaudeMd.
func front(text string) (skills []string, omit bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	head, ok := strings.CutPrefix(text, "---\n")
	if ok {
		head, _, ok = strings.Cut(head, "\n---")
	}
	if !ok {
		return nil, false
	}
	list := false
	for line := range strings.Lines(head) {
		line = strings.TrimRight(line, "\n")
		if item, ok := strings.CutPrefix(strings.TrimSpace(line), "- "); list && ok {
			skills = append(skills, strings.Trim(item, `"' `))
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(line, " ") {
			continue
		}
		v = strings.TrimSpace(v)
		list = k == "skills"
		if k == "omitClaudeMd" {
			omit = v == "true"
		}
		if list {
			for s := range strings.SplitSeq(strings.Trim(v, "[]"), ",") {
				if s = strings.Trim(strings.TrimSpace(s), `"'`); s != "" {
					skills = append(skills, s)
				}
			}
		}
	}
	return skills, omit
}

// title: a path under root or a projects' folder as within it
// (backend/CLAUDE.md), the root's own files and the rest from the home
// (~/lab/crew/CLAUDE.md).
func (w *walk) title(p string, dir bool) string {
	t := tilde(p, w.home)
	for _, d := range append([]string{w.root}, w.projects...) {
		if rel, err := filepath.Rel(d, p); err == nil && within(p, d) && (dir || strings.ContainsRune(rel, filepath.Separator)) {
			return filepath.ToSlash(rel) + map[bool]string{true: "/"}[dir]
		}
	}
	if dir {
		t += "/"
	}
	return t
}

func (w *walk) expand(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return w.home + p[1:]
	}
	return p
}

// parsed: what the JSON file p holds, nothing when it is not there or does not parse.
func parsed[T any](p string) (v T) {
	b, _ := os.ReadFile(p)
	json.Unmarshal(b, &v)
	return v
}

// resolved: p with its links resolved, or p.
func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func warn(n *Node, w string) {
	if n != nil && !strings.Contains(n.Warn, w) {
		n.Warn = strings.TrimPrefix(n.Warn+"; "+w, "; ")
	}
}
