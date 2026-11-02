// Package scheme draws what a room's card scheme=auto:DIR shows, found
// afresh each time and written by nobody: the rules agents under DIR load
// and use, Crew's own packages, and the devices it syncs.
package scheme

//go:generate go run ./gen crew.json

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/platform"
)

// The scheme as the page draws it.
type Scheme struct {
	Title    string    `json:"title"`
	Sections []Section `json:"sections"`
	Links    []*Link   `json:"links,omitempty"` // edges whose ends lie in two sections: how the rules' groups work together
}

// Link: an edge from a node of one section to a node of another.
type Link struct {
	From  End    `json:"from"`
	To    End    `json:"to"`
	Kind  string `json:"kind,omitempty"`
	Label string `json:"label,omitempty"`
}

// End: a node by its section and its id there.
type End struct {
	Sec string `json:"sec"`
	ID  string `json:"id"`
}

type Section struct {
	ID     string            `json:"id"`
	Title  string            `json:"title"`
	Tier   int               `json:"tier,omitempty"` // a rules' group's level on the page, 1 the top; the sections of a tier side by side
	Dir    string            `json:"dir,omitempty"`
	Legend map[string]string `json:"legend,omitempty"`
	Nodes  []*Node           `json:"nodes"`
	Edges  []*Edge           `json:"edges"`
	byID   map[string]*Node
}

type Node struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Type    string    `json:"type,omitempty"`
	Sub     string    `json:"sub,omitempty"`
	Size    string    `json:"size,omitempty"`
	Warn    string    `json:"warn,omitempty"`
	Crew    []string  `json:"crew,omitempty"`
	Role    string    `json:"role,omitempty"`
	Users   *[]string `json:"users,omitempty"`   // a repository's rules: the agents whose tasks go there; none is an empty list
	Harness bool      `json:"harness,omitempty"` // a harness's own rules, read in every session: they head the scheme
	File    string    `json:"file,omitempty"`    // an agent's md, shown in its box
	role    string    // an agent's role file, folded into its box once grouped
}

type Edge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Kind  string `json:"kind,omitempty"`
	Label string `json:"label,omitempty"`
}

// Live: what the scheme takes from Crew. Pipeline: the members of each
// pipeline room not put away, its responsible first.
type Live struct {
	Dir      string // Crew's data
	Roles    map[string]string
	Pipeline [][]string
	Known    func(string) bool
	Peers    peer.Config
	States   []peer.State
	UIAddr   string
}

// Root: the directories a card names, Crew's folder first and then the
// projects' (auto:~/lab/crew,~/work), each under the home and existing;
// resolved, joined the same way.
func Root(dirs, home string) (string, error) {
	var out []string
	for _, dir := range strings.Split(dirs, ",") {
		root, err := rootDir(strings.TrimSpace(dir), home)
		if err != nil {
			return "", err
		}
		out = append(out, root)
	}
	return strings.Join(out, ","), nil
}

func rootDir(dir, home string) (string, error) {
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		dir = home + dir[1:]
	}
	root, err := filepath.EvalSymlinks(dir)
	if err == nil && !filepath.IsAbs(root) {
		err = errors.New("a full path")
	}
	if err != nil {
		return "", fmt.Errorf("scheme root %q: %w", dir, err)
	}
	if h, _ := filepath.EvalSymlinks(home); !within(root, h) {
		return "", fmt.Errorf("scheme root %q: not under the home", dir)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("scheme root %q: not a directory", dir)
	}
	return root, nil
}

func Build(root, home string, l Live) Scheme {
	dirs := strings.Split(root, ",")
	r, h := resolved(dirs[0]), resolved(home)
	var plugins []string // the Crew plugins: installed for Crew's folder alone
	for agents := range pluginAgents(r, h) {
		plugins = append(plugins, filepath.Dir(agents))
	}
	groups, links := grouped(rules(dirs[0], dirs[1:], home, l), r, plugins, l.Dir)
	return Scheme{Title: tilde(dirs[0], home), Sections: append(groups, crew(l.Dir), devices(l)), Links: links}
}

// The rules' groups, each a section of its own, by tier: the harnesses' own rules, settings and memory, what is
// installed into them for every agent (the skills of their plugins), and the orchestrator, which works through its
// harness's session, at the top; Crew's folder, its data, its mods and its loops (Crew runs them, a plugin's command
// is what they run), Crew's own agent, a task's developer, and the memory the agents read, under them — but the
// memory Crew keeps for a plugin's agents stands with the plugin; then what the Crew plugins bring as tools
// and framework: skills, commands, and the agents of their own roles. An agent stands where its md comes from, the
// md in its box. The edges across the groups are the scheme's links.
var groups = []struct {
	id, title string
	tier      int
}{{"harnesses", "Харнесы", 1}, {"crew-rules", "Crew", 2}, {"plugins", "Плагины Crew", 3}}

func grouped(s Section, root string, plugins []string, data string) ([]Section, []*Link) {
	in := map[string]string{}
	for _, n := range s.Nodes {
		in[n.ID] = group(n, root, plugins, data)
	}
	for _, n := range s.Nodes { // the memory Crew keeps for a plugin's agents (memory/<plugin>/ in its data) stands with the plugin
		rel, err := filepath.Rel(resolved(data), resolved(n.ID))
		if part := strings.Split(filepath.ToSlash(rel), "/"); err == nil && len(part) > 1 && part[0] == "memory" {
			if p := s.byID["plugin:"+part[1]]; p != nil && p.Type == "plugin" {
				in[n.ID] = "plugins"
			}
		}
	}
	for _, n := range s.Nodes { // a harness's memory the agents read is Crew's: the harnesses keep the orchestrator's alone
		if n.Type != "data" || in[n.ID] != "harnesses" {
			continue
		}
		read := func(by func(string) bool) bool {
			return slices.ContainsFunc(s.Edges, func(e *Edge) bool {
				f := s.byID[e.From]
				return e.To == n.ID && f != nil && f.Type == "agent" && by(f.ID)
			})
		}
		if read(func(id string) bool { return id != "agent:orchestrator" }) && !read(func(id string) bool { return id == "agent:orchestrator" }) {
			in[n.ID] = "crew-rules"
		}
	}
	for _, n := range s.Nodes { // an agent stands where its md comes from: a plugin's, the plugin's; Crew's, Crew's
		if in[n.ID] != "" {
			continue
		}
		in[n.ID] = "crew-rules"
		for _, e := range s.Edges {
			if f := s.byID[e.From]; e.To == n.ID && f != nil && f.Type == "file" {
				in[n.ID] = in[e.From]
				break
			}
		}
	}
	// An agent's md folds into its box: the md's lines are the agent's.
	folded := map[string]bool{}
	for _, n := range s.Nodes {
		if r := s.byID[n.role]; n.Type == "agent" && r != nil {
			n.File, folded[r.ID] = r.Title, true
			if r.Harness { // a harness's own md: the box says whose, as that harness's other files do
				n.Sub = join(n.Sub, r.Sub)
			}
			if r.Warn != "" {
				warn(n, r.Warn)
			}
			for _, e := range s.Edges {
				if e.From == r.ID {
					e.From = n.ID
				}
				if e.To == r.ID {
					e.To = n.ID
				}
			}
		}
	}
	seen := map[Edge]bool{}
	s.Edges = slices.DeleteFunc(s.Edges, func(e *Edge) bool {
		k := *e
		k.Label = ""
		dup := e.From == e.To || seen[k]
		seen[k] = true
		return dup
	})
	secs := map[string]*Section{}
	for _, g := range groups {
		sec := newSection(g.id, g.title, "", s.Legend)
		sec.Tier = g.tier
		secs[g.id] = &sec
	}
	for _, n := range s.Nodes {
		if !folded[n.ID] {
			secs[in[n.ID]].add(*n)
		}
	}
	var links []*Link
	for _, e := range s.Edges {
		if a, b := in[e.From], in[e.To]; a == b {
			secs[a].Edges = append(secs[a].Edges, e)
		} else {
			links = append(links, &Link{End{a, e.From}, End{b, e.To}, e.Kind, e.Label})
		}
	}
	var out []Section
	for _, g := range groups {
		if len(secs[g.id].Nodes) > 0 {
			out = append(out, *secs[g.id])
		}
	}
	return out, links
}

// group: which of the rules' groups a node is in. The orchestrator is the harnesses', another agent its md's ("":
// grouped finds it); a path
// of a Crew plugin's, the plugins'; under Crew's folder or its data, Crew's; any other — a plugin the harness has for
// every session among them — a harness's.
func group(n *Node, root string, plugins []string, data string) string {
	kind, _, _ := strings.Cut(n.ID, ":")
	switch {
	case n.Harness || n.ID == "agent:orchestrator":
		return "harnesses"
	case n.Type == "agent":
		return ""
	case n.Type == "mod" || kind == "loops":
		return "crew-rules"
	case slices.Contains([]string{"plugin", "cmd"}, kind):
		return "plugins"
	}
	p := resolved(n.ID)
	for _, d := range plugins {
		if within(p, resolved(d)) {
			return "plugins"
		}
	}
	if within(p, root) || within(p, resolved(data)) {
		return "crew-rules"
	}
	return "harnesses"
}

func newSection(id, title, dir string, legend map[string]string) Section {
	return Section{ID: id, Title: title, Dir: dir, Legend: legend, Nodes: []*Node{}, Edges: []*Edge{}, byID: map[string]*Node{}}
}

// add puts n in once; the node by its id either way.
func (s *Section) add(n Node) *Node {
	if old := s.byID[n.ID]; old != nil {
		return old
	}
	p := &n
	s.byID[n.ID] = p
	s.Nodes = append(s.Nodes, p)
	return p
}

// link draws an edge once; a label it brings again joins the edge's.
func (s *Section) link(from, to, kind, label string) {
	if from == "" || to == "" || from == to {
		return
	}
	for _, e := range s.Edges {
		if e.From == from && e.To == to && e.Kind == kind {
			if label != "" && !slices.Contains(strings.Split(e.Label, ", "), label) {
				e.Label = strings.TrimPrefix(e.Label+", "+label, ", ")
			}
			return
		}
	}
	s.Edges = append(s.Edges, &Edge{from, to, kind, label})
}

//go:embed crew.json
var crewJSON []byte

// crew: Crew's packages, their imports of each other, and the files of its
// data each joins onto that directory, those of them there: JSON files and
// directories.
func crew(dir string) Section {
	s := newSection("crew", "Устройство Crew", "lr", map[string]string{"loads": "левый пакет импортирует правый", "use": "левый открывает этот файл"})
	var pkgs []struct {
		Path    string
		Imports []string // reduced; a base's are none
		Opens   []string
		Users   []string // a base's importers
	}
	json.Unmarshal(crewJSON, &pkgs)
	for _, p := range pkgs {
		n := s.add(Node{ID: p.Path, Title: p.Path, Type: "package"})
		if p.Users != nil {
			n.Users = &p.Users
		}
	}
	for _, p := range pkgs {
		for _, i := range p.Imports {
			s.link(p.Path, i, "", "")
		}
		for _, f := range p.Opens {
			path := filepath.Join(dir, f)
			fi, err := os.Stat(path)
			if err != nil || !fi.IsDir() && filepath.Ext(f) != ".json" {
				continue
			}
			n := Node{ID: path, Title: f, Type: "config", Size: kb(fi.Size())}
			if fi.IsDir() {
				st := dirStat(path, true)
				n.Title, n.Type, n.Size = n.Title+"/", "data", st.size()
			}
			s.add(n)
			s.link(p.Path, path, "reads", "")
		}
	}
	return s
}

// devices: this one, the devices it dials and lets in, and the hosts a
// proxy serves its page at (CREW_UI_HOSTS).
func devices(l Live) Section {
	s := newSection("devices", "Устройства", "lr", map[string]string{"use": "левый ходит к правому"})
	host, _ := os.Hostname()
	s.add(Node{ID: "self", Title: strings.TrimSuffix(host, ".local"), Type: "package", Sub: join(l.Peers.Listen, platform.Version())})
	now := time.Now()
	for _, p := range l.States {
		n := s.add(Node{ID: p.Pub, Title: cmp.Or(p.Name, p.Addr), Type: "package", Sub: join(p.Addr, p.Build)})
		state := "нет связи"
		if p.Connected {
			state = "на связи"
		} else if at := lastSeen(l.Dir, p); !at.IsZero() && now.Sub(at) > 24*time.Hour {
			n.Warn = fmt.Sprintf("нет связи %d дн.", int(now.Sub(at).Hours()/24))
		}
		s.link("self", p.Pub, "calls", "dial · "+state)
	}
	for _, k := range l.Peers.Allow {
		if s.byID[k] != nil { // dialed and let in: one way between the two, not a loop
			s.link("self", k, "calls", "allow")
			continue
		}
		s.add(Node{ID: k, Title: k[:min(8, len(k))] + "…", Type: "package"})
		s.link(k, "self", "calls", "allow")
	}
	for h := range strings.SplitSeq(platform.Getenv("UI_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			s.add(Node{ID: "https://" + h, Title: h, Type: "config"})
			s.link("https://"+h, "self", "calls", l.UIAddr)
		}
	}
	return s
}

// lastSeen: the peer's last sync since the daemon started, or else the last
// write of its own feeds here.
// ponytail: a feed's mtime is when its last entry came, not when the peer was last up.
func lastSeen(dir string, p peer.State) time.Time {
	if p.LastSync > 0 {
		return time.UnixMilli(p.LastSync)
	}
	var at time.Time
	feeds, _ := filepath.Glob(filepath.Join(dir, "rooms", "*", p.Pub+".jsonl"))
	for _, f := range feeds {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(at) {
			at = fi.ModTime()
		}
	}
	return at
}

// stat: a directory's files, their bytes, and those over 16 KB.
type stat struct {
	n, big int
	bytes  int64
}

func (st stat) size() string {
	return plural(st.n, "файл", "файла", "файлов") + ", " + kb(st.bytes)
}

// dirStat counts the files right in dir, or all under it when deep.
func dirStat(dir string, deep bool) stat {
	var st stat
	filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if e.IsDir() {
			if !deep && p != dir {
				return filepath.SkipDir
			}
			return nil
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			st.n, st.bytes = st.n+1, st.bytes+fi.Size()
			if fi.Size() > 16<<10 {
				st.big++
			}
		}
		return nil
	})
	return st
}

// kb: 5,2 КБ; 1,2 МБ past a megabyte.
func kb(n int64) string {
	v, u := float64(n)/1024, "КБ"
	if n >= 1<<20 {
		v, u = v/1024, "МБ"
	}
	return strings.Replace(fmt.Sprintf("%.1f %s", v, u), ".", ",", 1)
}

// plural: n and its word in Russian: 1 файл, 3 файла, 5 файлов.
func plural(n int, one, few, many string) string {
	w := many
	if n%10 == 1 && n%100 != 11 {
		w = one
	} else if n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14) {
		w = few
	}
	return fmt.Sprintf("%d %s", n, w)
}

// tilde: a path as the home's: ~/projects.
func tilde(p, home string) string {
	if within(p, home) {
		return "~" + filepath.ToSlash(p[len(home):])
	}
	return filepath.ToSlash(p)
}

// within: p is dir or under it.
func within(p, dir string) bool {
	return dir != "" && (p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator)))
}

func join(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}
