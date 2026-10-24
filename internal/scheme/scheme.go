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
	"math"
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
}

type Edge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Kind  string `json:"kind,omitempty"`
	Label string `json:"label,omitempty"`
}

// Live: what the scheme takes from Crew. Pipeline: the members of each
// pipeline room not put away, its responsible first; Rooms: the rooms not
// put away that have a responsible.
type Live struct {
	Dir      string // Crew's data
	Roles    map[string]string
	Pipeline [][]string
	Rooms    []Room
	Known    func(string) bool
	Peers    peer.Config
	States   []peer.State
	UIAddr   string
}

// Room: a room's responsible and where its card says its work goes.
type Room struct{ Responsible, MR, Branch, Stand string }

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
	groups, links := grouped(rules(dirs[0], dirs[1:], home, l), resolved(dirs[0]), dirs[1:], resolved(home), l.Dir)
	return Scheme{Title: tilde(dirs[0], home), Sections: append(groups, crew(l.Dir), devices(l)), Links: links}
}

// The rules' groups, each a section of its own: the harnesses' own rules, settings and memory; Crew's folder, its
// data, its mods and its loops (Crew runs them, a plugin's command is what they run); the agents, the orchestrator
// among them — what works, whoever brought its role; what plugins bring as tools and framework — roles, skills,
// commands; and the projects the agents' tasks go to, their repositories' own rules. The edges across them are
// the scheme's links.
var groups = []struct{ id, title string }{{"harnesses", "Харнесы"}, {"crew-rules", "Crew"}, {"agents", "Агенты"}, {"plugins", "Плагины Crew"}, {"projects", "Проекты"}}

func grouped(s Section, root string, projects []string, home, data string) ([]Section, []*Link) {
	in := map[string]string{}
	for _, n := range s.Nodes {
		in[n.ID] = group(n, root, projects, home, data)
	}
	secs := map[string]*Section{}
	for _, g := range groups {
		sec := newSection(g.id, g.title, "", s.Legend)
		secs[g.id] = &sec
	}
	for _, n := range s.Nodes {
		secs[in[n.ID]].add(*n)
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
	return order(out, links), links
}

// order: the groups side by side so that neighbours share the most links, the fewest going over a group between
// them; of orders as good, the nearest the groups' own.
// A group whose links all go to one other hangs under it on the page: it takes no place in the line, it comes last.
func order(all []Section, links []*Link) []Section {
	pair := func(a, b string) [2]string { return [2]string{min(a, b), max(a, b)} }
	w, partners := map[[2]string]int{}, map[string]map[string]bool{}
	for _, l := range links {
		w[pair(l.From.Sec, l.To.Sec)]++
		for _, e := range [][2]string{{l.From.Sec, l.To.Sec}, {l.To.Sec, l.From.Sec}} {
			if partners[e[0]] == nil {
				partners[e[0]] = map[string]bool{}
			}
			partners[e[0]][e[1]] = true
		}
	}
	var secs, hung []Section
	for _, s := range all {
		if len(partners[s.ID]) == 1 {
			hung = append(hung, s)
		} else {
			secs = append(secs, s)
		}
	}
	idx := make([]int, len(secs))
	for i := range idx {
		idx[i] = i
	}
	best, score := slices.Clone(idx), math.MinInt
	var perm func(k int)
	perm = func(k int) {
		if k == len(idx) {
			s := 0
			for i := range idx {
				if i > 0 {
					s += 100 * w[pair(secs[idx[i-1]].ID, secs[idx[i]].ID)]
				}
				s -= abs(i - idx[i])
			}
			if s > score {
				best, score = slices.Clone(idx), s
			}
			return
		}
		for i := k; i < len(idx); i++ {
			idx[k], idx[i] = idx[i], idx[k]
			perm(k + 1)
			idx[k], idx[i] = idx[i], idx[k]
		}
	}
	perm(0)
	out := make([]Section, len(secs))
	for i, j := range best {
		out[i] = secs[j]
	}
	return append(out, hung...)
}

func abs(n int) int { return max(n, -n) }

// group: which of the rules' groups a node is in. An agent is the agents'; a path of a plugin's (under a harness's
// plugins/), the plugins'; of a project, the projects'; under Crew's folder or its data, Crew's; any other, a harness's.
func group(n *Node, root string, projects []string, home, data string) string {
	kind, _, _ := strings.Cut(n.ID, ":")
	switch {
	case n.Harness:
		return "harnesses"
	case n.Type == "agent":
		return "agents"
	case n.Type == "mod" || kind == "loops":
		return "crew-rules"
	case slices.Contains([]string{"plugin", "cmd"}, kind):
		return "plugins"
	}
	p := resolved(n.ID)
	if strings.Contains(filepath.ToSlash(n.ID), "/plugins/") && within(n.ID, home) {
		return "plugins"
	}
	for _, d := range projects {
		if d = resolved(d); d != root && within(p, d) {
			return "projects"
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

// tilde: a path as the home's: ~/acme.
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
