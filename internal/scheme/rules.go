package scheme

import (
	"cmp"
	"encoding/json"
	"fmt"
	"github.com/rasa04/crew/internal/flow"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"
)

const noClaude = "Claude Code этот файл не читает"

// walk gathers the rules section: rule files as reached, the files their
// links point at, and the skills installed, by name.
type walk struct {
	Section
	root, home string
	projects   []string
	plugins    map[string]string // a plugin's agents folder → the plugin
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
// and its context plugins' — what those agents open by their texts, and the
// rules of the repositories in projects, under the agents working there.
func rules(root string, projects []string, home string, l Live) Section {
	root, home = resolved(root), resolved(home)
	w := &walk{
		Section: newSection("rules", "Правила агентов", "", map[string]string{
			"loads": "верхний — в контексте всего, что ниже по ветке, с самого старта",
			"link":  "верхний — оригинал, нижний — симлинк на него",
			"use":   "верхний открывает нижний по ходу работы",
			"part":  "плагин Crew приносит роль или скилл",
		}),
		root: root, projects: projects, home: home, l: l, targets: map[string]bool{}, skills: installed(root, home),
		pathRe: regexp.MustCompile(`(?:~|\$HOME|` + regexp.QuoteMeta(home) + `)(/[^\s` + "`" + `'"()<>«»,;*\[\]{}|]*)`),
	}
	var claude []string // Claude Code's own: each loads under the project's
	for _, h := range harnesses(home) {
		if id := w.file(h.path, "file"); id != "" {
			n := w.byID[id]
			n.Harness, n.Sub = true, h.name
			if h.name == "Claude Code" {
				claude = append(claude, id)
			}
		}
	}
	global := ""
	if len(claude) > 0 {
		global = claude[len(claude)-1]
	}
	project := w.file(filepath.Join(root, "CLAUDE.md"), "file")
	if a := w.file(filepath.Join(root, "AGENTS.md"), "file"); a != "" && project == "" {
		warn(w.byID[a], noClaude)
	}
	for _, c := range claude {
		w.link(c, project, "", "")
	}
	base := cmp.Or(project, global)
	for _, f := range []string{"settings.json", "settings.local.json"} { // Claude Code reads them for every session under root
		w.link(base, w.file(filepath.Join(root, ".claude", f), "config"), "reads", "")
	}

	taken := map[string]bool{} // the skills roles preload or name: the orchestrator hands those out
	seen := map[string]bool{}
	w.plugins = pluginAgents(root, home)
	for _, dir := range append([]string{filepath.Join(root, ".claude", "agents"), filepath.Join(home, ".claude", "agents")}, slices.Sorted(maps.Keys(w.plugins))...) {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if p := filepath.Join(dir, e.Name()); filepath.Ext(p) == ".md" && !seen[resolved(p)] {
				seen[resolved(p)] = true
				w.role(p, base, taken)
			}
		}
	}
	if l.Known != nil && l.Known("orchestrator") {
		const o = "agent:orchestrator"
		w.add(Node{ID: o, Title: "orchestrator", Type: "agent", Crew: []string{"orchestrator"}})
		w.link(base, o, "", "")
		w.dir(o, filepath.Join(home, ".claude", "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(root, "-"), "memory"), "")
		if b, err := os.ReadFile(project); err == nil {
			for _, n := range w.named(string(b)) {
				if !taken[n] {
					w.link(o, w.skill(n), "calls", "")
				}
			}
		}
	}
	w.repos()
	w.contexts()
	w.crewOwn()
	w.linkTargets()
	w.crewParts()
	return w.Section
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
	for line := range strings.Lines(string(b)) { // @path lines: Claude Code reads that file in with this one
		f := strings.Fields(line)
		if len(f) == 0 || len(f[0]) < 2 || f[0][0] != '@' {
			continue
		}
		imp := w.expand(f[0][1:])
		if !filepath.IsAbs(imp) {
			imp = filepath.Join(filepath.Dir(p), imp)
		}
		w.link(w.file(imp, "file"), p, "import", "")
	}
	return p
}

// role: a role file under the rules it stacks on and its preloaded skills,
// its agent under it, and what its texts send that agent to open.
func (w *walk) role(p, base string, taken map[string]bool) {
	b, err := os.ReadFile(p)
	id := w.file(p, "file")
	if err != nil || id == "" {
		return
	}
	if plugin := w.plugins[filepath.Dir(p)]; plugin != "" { // a plugin's copy in Claude Code's cache: told by the plugin
		w.byID[id].Title = plugin + "/agents/" + filepath.Base(p)
	}
	preload, omit := front(string(b))
	if omit { // omitClaudeMd: the role starts from its own text
		base = ""
	}
	name := strings.TrimSuffix(filepath.Base(p), ".md")
	role, crewRole := strings.CutPrefix(name, "crew-agent-")
	a := Node{ID: "agent:" + role, Title: role, Type: "agent"}
	if crewRole {
		if a.Crew = w.fixed(role); a.Crew == nil {
			a.Role = role
		}
	}
	w.add(a)
	w.link(id, a.ID, "", "")
	text := string(b)
	under := base
	for _, sk := range preload {
		taken[sk] = true
		s, ok := w.skills[sk]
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
	for _, n := range w.named(text) {
		if !slices.Contains(preload, n) {
			taken[n] = true
			w.link(a.ID, w.skill(n), "calls", "")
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
		if slices.ContainsFunc(slices.Collect(maps.Values(w.skills)), func(k skill) bool { return resolved(filepath.Dir(k.path)) == resolved(dir) }) {
			continue // a skill's own folder, named in its text: no notes of the agent's
		}
		if n := w.dir(a.ID, dir, file); n != nil && !within(dir, w.root) {
			warn(n, "правило вне репозитория")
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
	if n := w.byID[id]; n != nil && n.Title != name {
		n.Title, n.Sub = name, s.sub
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

// repos: the rules of the repositories right in the projects' folders,
// under the agents whose tasks go there: only they read them; copies byte
// for byte (worktrees) are one node.
func (w *walk) repos() {
	type group struct {
		key  string
		dirs []string
	}
	var groups []*group
	var ents []string
	for _, dir := range w.projects {
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			if e.IsDir() { // a linked directory is another's name
				ents = append(ents, filepath.Join(dir, e.Name()))
			}
		}
	}
	for _, d := range ents {
		c, a := filepath.Join(d, "CLAUDE.md"), filepath.Join(d, "AGENTS.md")
		cb, cerr := os.ReadFile(c)
		ab, aerr := os.ReadFile(a)
		if cerr != nil && aerr != nil || w.targets[resolved(c)] || w.targets[resolved(a)] { // none, or a link's original, drawn already
			continue
		}
		key := fmt.Sprint(cerr == nil, aerr == nil, "\x00", string(cb), "\x00", string(ab))
		if i := slices.IndexFunc(groups, func(g *group) bool { return g.key == key }); i >= 0 {
			groups[i].dirs = append(groups[i].dirs, d)
		} else {
			groups = append(groups, &group{key, []string{d}})
		}
	}
	for _, g := range groups {
		users := w.users(g.dirs)
		if len(*users) == 0 { // no agent's work goes there: nobody reads them
			continue
		}
		top := w.file(filepath.Join(g.dirs[0], "CLAUDE.md"), "file")
		if top == "" {
			top = w.file(filepath.Join(g.dirs[0], "AGENTS.md"), "file")
			warn(w.byID[top], noClaude)
		}
		n := w.byID[top]
		if k := len(g.dirs) - 1; k > 0 {
			n.Sub = "и " + plural(k, "копия", "копии", "копий")
		}
		n.Users = users
		for _, u := range *users {
			if a := w.byID["agent:"+w.l.Roles[u]]; a != nil {
				w.link(a.ID, top, "reads", "")
			}
		}
	}
}

// linkTargets draws what links point at above them: the file, or its
// repository when several of its files are linked to; a file drawn already
// (a rule file of root's) is its own, whatever its repository.
func (w *walk) linkTargets() {
	repo := func(p string) string {
		for d := filepath.Dir(p); within(d, w.home) && d != w.home; d = filepath.Dir(d) {
			if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
				return d
			}
		}
		return ""
	}
	in := map[string]map[string]bool{}
	drawn := func(p string) bool { return w.byID[p] != nil }
	skill := func(l link) bool { n := w.byID[l.node]; return n != nil && n.Type == "skill" }
	for _, l := range w.links {
		if r := repo(l.target); r != "" && !drawn(l.target) && !skill(l) {
			if in[r] == nil {
				in[r] = map[string]bool{}
			}
			in[r][l.target] = true
		}
	}
	for _, l := range w.links {
		if skill(l) { // a skill is a name, not a file: it shows where it really lives, no box of its file
			n := w.byID[l.node]
			if !strings.Contains(n.Title, "/") {
				n.Title = tilde(filepath.Dir(l.target), w.home) + "/" + n.Title
			}
			continue
		}
		src := l.target
		if r := repo(src); !drawn(src) && len(in[r]) > 1 {
			src = r
			w.add(Node{ID: r, Title: w.title(r, true), Type: "dir"})
		} else if fi, err := os.Stat(src); err == nil {
			w.add(Node{ID: src, Title: w.title(src, false), Type: "file", Size: kb(fi.Size())})
		}
		w.link(src, l.node, "symlink", "")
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

var tickRe = regexp.MustCompile("`([A-Za-z0-9_:-]+)`")

// users: the responsible of the rooms whose card points into one of dirs:
// its MR is that repository's (…/core/backend/-/merge_requests/1), or
// its branch or stand names it (core_api/v3 feature/X).
func (w *walk) users(dirs []string) *[]string {
	out := []string{}
	for _, r := range w.l.Rooms {
		words := strings.FieldsFunc(r.Branch+" "+r.Stand, func(c rune) bool {
			return !unicode.IsLetter(c) && !unicode.IsDigit(c) && !strings.ContainsRune("_-.", c)
		})
		for _, m := range mrRe.FindAllStringSubmatch(r.MR, -1) {
			words = append(words, m[1])
		}
		for _, d := range dirs {
			if slices.Contains(words, filepath.Base(d)) && !slices.Contains(out, r.Responsible) {
				out = append(out, r.Responsible)
			}
		}
	}
	slices.Sort(out)
	return &out
}

var mrRe = regexp.MustCompile(`/([^/\s()\[\]]+)/-/merge_requests/\d+`)

// harnesses: the rule files each harness on this device reads in every
// session: Claude Code's managed policy and the user's, Codex's (its
// override first), Beholder's; on macOS, Linux and Windows alike.
func harnesses(home string) []struct{ path, name string } {
	claude := cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude"))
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
// the roles and skills it brings.
func (w *walk) contexts() {
	for dir, name := range w.plugins {
		home := filepath.Dir(dir)
		id := "plugin:" + name
		var v struct{ Version string }
		b, _ := os.ReadFile(filepath.Join(home, ".claude-plugin", "plugin.json"))
		json.Unmarshal(b, &v)
		for _, n := range w.Nodes {
			if n.ID != id && within(n.ID, home) {
				w.add(Node{ID: id, Title: name, Type: "plugin", Sub: v.Version})
				w.link(id, n.ID, "provides", "")
			}
		}
		if w.byID[id] == nil {
			continue
		}
		w.tools(id, name, home)
		for _, f := range []string{"settings.json", "settings.local.json"} { // the settings that switch it on
			var set struct{ EnabledPlugins map[string]bool }
			p := filepath.Join(w.root, ".claude", f)
			b, _ := os.ReadFile(p)
			json.Unmarshal(b, &set)
			for key, on := range set.EnabledPlugins {
				if on && strings.HasPrefix(key, name+"@") && w.byID[p] != nil {
					w.link(p, id, "", "")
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
		json.Unmarshal(b, &f)
		p := filepath.Join(home, flow.File)
		w.add(Node{ID: p, Title: name + "/" + flow.File, Type: "config", Sub: join(plural(len(f.Track), "шаг", "шага", "шагов"), plural(len(f.Pipeline), "пайплайн-комната", "пайплайн-комнаты", "пайплайн-комнат"))})
		w.link(id, p, "provides", "")
	}
	var loops []struct{ Cmd []string }
	b, _ := os.ReadFile(filepath.Join(w.l.Dir, "loops.json"))
	json.Unmarshal(b, &loops)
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
		var v struct{ Version string }
		var h struct{ Modules []string }
		b, _ := os.ReadFile(filepath.Join(src, ".claude-plugin", "plugin.json"))
		json.Unmarshal(b, &v)
		b, _ = os.ReadFile(filepath.Join(src, "hooks", "hooks.json"))
		json.Unmarshal(b, &h)
		id := "plugin:" + p.Name
		w.add(Node{ID: id, Title: w.title(src, true), Type: "mod", Sub: v.Version})
		w.add(Node{ID: w.root, Title: w.title(w.root, true), Type: "dir"}) // Crew itself: the mod is its part
		w.link(w.root, id, "provides", "")
		for _, mod := range h.Modules {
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
	p := filepath.Join(cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(w.home, ".claude")), "settings.json")
	var set struct{ EnabledPlugins map[string]bool }
	b, _ := os.ReadFile(p)
	json.Unmarshal(b, &set)
	for key, on := range set.EnabledPlugins {
		name, _, _ := strings.Cut(key, "@")
		if id := "plugin:" + name; on && w.byID[id] != nil {
			if w.byID[p] == nil {
				w.add(Node{ID: p, Title: w.title(p, false), Type: "config", Sub: "Claude Code", Harness: true})
			}
			w.link(p, id, "reads", "включает") // a mention, not a load: the plugin is Crew's
		}
	}
}

// crewParts hangs what Crew's folder holds and links point at under Crew
// itself: its AGENTS.md, which CLAUDE.md links to, and the skill crew, whose
// folder the user's skills link to.
func (w *walk) crewParts() {
	if w.byID[w.root] == nil {
		return
	}
	for _, l := range w.links {
		switch n := w.byID[l.node]; {
		case !within(l.target, w.root):
		case n != nil && n.Type == "skill": // the skill itself, which lives here
			w.link(w.root, l.node, "provides", "")
		case w.byID[l.target] != nil:
			w.link(w.root, l.target, "provides", "")
		}
	}
}

// pluginAgents: the agents folders of the plugins installed for root alone
// (its project or local scope), a context plugin's roles, each to its plugin.
func pluginAgents(root, home string) map[string]string {
	var inst struct {
		Plugins map[string][]struct{ Scope, ProjectPath, InstallPath string }
	}
	b, _ := os.ReadFile(filepath.Join(home, ".claude", "plugins", "installed_plugins.json"))
	json.Unmarshal(b, &inst)
	out := map[string]string{}
	for key, list := range inst.Plugins {
		for _, i := range list {
			if i.Scope != "user" && resolved(i.ProjectPath) == root {
				out[filepath.Join(i.InstallPath, "agents")], _, _ = strings.Cut(key, "@")
			}
		}
	}
	return out
}

// installed: the skills a session under root finds: the project's, the
// user's, and the plugins' Claude Code installed, the first of a name winning.
func installed(root, home string) map[string]skill {
	out := map[string]skill{}
	put := func(name, path, sub string) {
		if _, ok := out[name]; !ok {
			if _, err := os.Stat(path); err == nil {
				out[name] = skill{path, sub}
			}
		}
	}
	for _, d := range []string{filepath.Join(root, ".claude", "skills"), filepath.Join(home, ".claude", "skills")} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			p := filepath.Join(d, e.Name())
			put(e.Name(), filepath.Join(p, "SKILL.md"), "")
		}
	}
	var inst struct {
		Plugins map[string][]struct{ InstallPath string }
	}
	b, _ := os.ReadFile(filepath.Join(home, ".claude", "plugins", "installed_plugins.json"))
	json.Unmarshal(b, &inst)
	for _, key := range slices.Sorted(maps.Keys(inst.Plugins)) {
		plugin, market, _ := strings.Cut(key, "@")
		for _, i := range inst.Plugins[key] {
			at := resolved(i.InstallPath) // a cache: where it is linked from says nothing
			put(plugin, filepath.Join(at, "SKILL.md"), market)
			subs, _ := filepath.Glob(filepath.Join(at, "skills", "*", "SKILL.md"))
			for _, s := range subs {
				put(filepath.Base(filepath.Dir(s)), s, market)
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
	if dir && p == w.root { // root itself: by its own name, not "./"
		return t + "/"
	}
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
