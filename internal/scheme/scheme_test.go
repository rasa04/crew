package scheme

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/peer"
)

// tree writes files (a "->" value is a symlink to that path) under dir.
func tree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		v := files[name]
		var err error
		if to, ok := strings.CutPrefix(v, "->"); ok {
			err = os.Symlink(filepath.Join(dir, to), p)
		} else if strings.HasSuffix(name, "/") {
			err = os.MkdirAll(p, 0o755)
		} else {
			err = os.WriteFile(p, []byte(v), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRulesDiscovered(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "proj")
	memory := "/.claude/projects/" + regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(root, "-") + "/memory/"
	task := "---\nname: crew-agent-task\nskills: [shared]\n---\nВ задаче — скиллом `deploy`; память: `~/notes/x.md`; Crew — `~/.claude/skills/crew/SKILL.md`; правила — как в `~/beh`.\n"
	tester := "---\nname: crew-agent-tester\nomitClaudeMd: true\nskills:\n  - shared\n---\nТестер.\n"
	tree(t, home, map[string]string{
		"beh/.git/":                              "",
		"beh/AGENTS.md":                          "общие",
		".claude/CLAUDE.md":                      "->beh/AGENTS.md",
		".codex/AGENTS.md":                       "->beh/AGENTS.md",
		".agents/AGENTS.md":                      "->beh/AGENTS.md",
		".claude/skills/deploy/SKILL.md":         "deploy",
		"notes/x.md":                             "x",
		"proj/rules/.git/":                       "",
		"proj/rules/CLAUDE.md":                   "project",
		"proj/rules/agents/crew-agent-task.md":   task,
		"proj/rules/agents/crew-agent-tester.md": tester,
		"proj/CLAUDE.md":                         "->proj/rules/CLAUDE.md",
		"proj/.claude/agents":                    "->proj/rules/agents",
		"proj/.claude/settings.json":             "{}",
		"proj/.claude/skills/shared/SKILL.md":    "Журнал — `~/proj/.claude/journals/<имя>.md`.",
		"proj/.claude/journals/a.md":             "a",
		"proj/.claude/journals/b.md":             strings.Repeat("b", 17<<10),
		"proj/core/CLAUDE.md":                    "# core\n@AGENTS.md\n",
		"proj/core/AGENTS.md":                    "core rules",
		"proj/wt-1/CLAUDE.md":                    "# core\n@AGENTS.md\n",
		"proj/wt-1/AGENTS.md":                    "core rules",
		"proj/puppet/AGENTS.md":                  "puppet",
		"proj/boot/AGENTS.md":                    "boot",
		"proj/boot/CLAUDE.md":                    "->proj/boot/AGENTS.md",
		memory[1:] + "MEMORY.md":                 "m",
		"ctx/agents/crew-agent-builder.md":       "---\nname: crew-agent-builder\nskills: [ctxskill]\n---\nСборщик.\n",
		"ctx/skills/ctxskill/SKILL.md":           "ctx",
		"proj/.claude/settings.local.json":       `{"enabledPlugins":{"ctx@m":true}}`,
		"ctx/crew-flow.json":                     `{"track":[{"step":"a"},{"step":"b"}],"pipeline":[{"room":"r","step":"a"}]}`,
		"ctx/cmd/ctxcmd/main.go":                 "package main",
		"ctx/hooks/pre-push":                     "#!/bin/sh\nctxcmd prepush",
		"ctx/hooks/hooks.json":                   "{}",
		"proj/core/.git/hooks/pre-push":          "->ctx/hooks/pre-push",
		"proj/boot/.git/hooks/pre-push":          "#!/bin/sh\nctxcmd prepush", // a copy of the plugin's hook
		"crewdata/loops.json":                    `[{"cmd":["/bin/ctxcmd","task"]},{"cmd":["/bin/other"]}]`,
		"proj/.claude-plugin/marketplace.json":   `{"plugins":[{"name":"crew","source":"./mod"}]}`,
		"proj/mod/.claude-plugin/plugin.json":    `{"version":"0.9.0"}`,
		"proj/mod/hooks/hooks.json":              `{"modules":["./register.ts"]}`,
		"proj/mod/hooks/register.ts":             "export const register = () => {}",
		".claude/settings.json":                  `{"enabledPlugins":{"crew@crew":true,"gone@m":true}}`,
		".claude/skills/crew":                    "->proj/skill",
		"proj/skill/SKILL.md":                    "crew",
		"ctx/.claude-plugin/plugin.json":         `{"name":"ctx","version":"2.0.0"}`,
		"other/agents/crew-agent-x.md":           "x",
	})
	ins := fmt.Sprintf(`{"plugins":{"ctx@m":[{"scope":"local","projectPath":%q,"installPath":%q}],"o@m":[{"scope":"user","installPath":%q}]}}`, root, filepath.Join(home, "ctx"), filepath.Join(home, "other"))
	tree(t, home, map[string]string{".claude/plugins/installed_plugins.json": ins})
	l := Live{
		Dir:      filepath.Join(home, "crewdata"),
		Roles:    map[string]string{"tester": "tester", "tester-2": "tester", "kim": "task", "orchestrator": "orchestrator"},
		Pipeline: [][]string{{"tester", "tester-2", "kim"}},
		Known:    func(n string) bool { return n == "orchestrator" },
	}
	s := rules(root, []string{root}, home, l)
	byTitle := map[string]*Node{}
	for _, n := range s.Nodes {
		byTitle[n.Title] = n
	}
	node := func(title string) *Node {
		t.Helper()
		n := byTitle[title]
		if n == nil {
			t.Fatalf("no node %q among %v", title, slices.Sorted(maps.Keys(byTitle)))
		}
		return n
	}
	edge := func(from, to, kind, label string) {
		t.Helper()
		f, g := node(from), node(to)
		if !slices.ContainsFunc(s.Edges, func(e *Edge) bool {
			return e.From == f.ID && e.To == g.ID && e.Kind == kind && e.Label == label
		}) {
			t.Errorf("no %s edge %s → %s %q", cmp.Or(kind, "loads"), from, to, label)
		}
	}

	if byTitle["~/beh/AGENTS.md"] != nil || byTitle["~/.codex/AGENTS.md"] != nil { // the orchestrator's harness md alone: not where its link leads, nor another harness's
		t.Error("a harness md's link origin or another harness drawn")
	}
	edge("~/.claude/CLAUDE.md", "orchestrator", "", "") // the harness's rules go to the sessions that get them, not into the project's file
	if g, p := node("~/.claude/CLAUDE.md").ID, node("~/proj/CLAUDE.md").ID; slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.From == g && (e.To == p || e.To == "agent:tester") }) {
		t.Error("the harness's rules drawn into the project's file, or into a role that starts from its own text")
	}
	// Each file links point at, over its link: no folder for a repository many of them live in.
	edge("rules/CLAUDE.md", "~/proj/CLAUDE.md", "symlink", "")
	edge("rules/agents/crew-agent-task.md", ".claude/agents/crew-agent-task.md", "symlink", "")
	for _, n := range s.Nodes {
		if n.Type == "dir" {
			t.Errorf("a folder drawn: %s", n.Title)
		}
	}
	edge("~/proj/CLAUDE.md", "shared", "", "")
	edge("shared", ".claude/agents/crew-agent-task.md", "", "")
	edge("shared", ".claude/agents/crew-agent-tester.md", "", "")
	edge(".claude/agents/crew-agent-task.md", "task", "", "")
	edge(".claude/agents/crew-agent-tester.md", "tester", "", "")
	edge("ctx/agents/crew-agent-builder.md", "builder", "", "") // a context plugin's role, installed for root alone
	// The Crew plugin over what it brings.
	edge("ctx", "builder", "provides", "") // its role's agent, the role standing with it
	edge("ctx", "ctxskill", "provides", "")
	edge(".claude/settings.local.json", "ctx", "enables", "") // the settings that switch it on
	// What else it brings: its flow, its command and the loops on it, its git hook and where it runs.
	edge("ctx", "ctx/crew-flow.json", "provides", "")
	if n := node("ctx/crew-flow.json"); n.Sub != "2 шага · 1 пайплайн-комната" {
		t.Errorf("flow: %q", n.Sub)
	}
	edge("ctx", "ctxcmd", "provides", "")
	if n := node("ctxcmd"); n.Type != "command" || n.Warn != "не установлена" {
		t.Errorf("command: %+v", n)
	}
	edge("ctxcmd", "лупы", "calls", "") // the plugin turns to Crew's loops, not they to it
	if n := node("лупы"); n.Sub != "1 луп" {
		t.Errorf("loops: %q", n.Sub)
	}
	edge("ctx/hooks/pre-push", "ctxcmd", "calls", "")
	if n := node("ctx/hooks/pre-push"); n.Sub != "boot, core" {
		t.Errorf("hook: %q", n.Sub)
	}
	if byTitle["ctx/hooks/hooks.json"] != nil {
		t.Error("Claude Code's hooks.json drawn as a git hook")
	}
	// Crew's own plugin over its mod; the orchestrator runs Crew by the skill crew.
	has := func(from, to, kind string) bool {
		return slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.From == from && e.To == to && e.Kind == kind })
	}
	if byTitle["~/.claude/skills/crew/"] != nil {
		t.Error("a skill's folder named in a text drawn as notes")
	}
	if n := node("~/proj/skill/crew"); n.Type != "skill" || byTitle["skill/SKILL.md"] != nil {
		t.Errorf("a linked skill: one box with where it lives: %+v", n)
	}
	if s.byID[root] != nil {
		t.Error("Crew's folder drawn: its group stands for it")
	}
	if p := filepath.Join(home, ".claude", "settings.json"); !has(p, "plugin:crew", "enables") || !s.byID[p].Harness {
		t.Errorf("Claude Code's user settings do not lead to the plugin they switch on: %+v", s.byID[p])
	}
	if n := s.byID["plugin:crew"]; n == nil || n.Type != "mod" || n.Title != "mod/" {
		t.Errorf("Crew's mod: %+v", n)
	}
	if !has("plugin:crew", filepath.Join(root, "mod", "hooks", "register.ts"), "provides") || !has("agent:orchestrator", filepath.Join(home, ".claude", "skills", "crew", "SKILL.md"), "calls") {
		t.Errorf("Crew's own plugin or skill: %v", s.Edges)
	}
	if n := node("ctx"); n.Type != "plugin" || n.Sub != "2.0.0" {
		t.Errorf("plugin: %q %q", n.Type, n.Sub)
	}
	if byTitle["x"] != nil || byTitle["crew-agent-x.md"] != nil {
		t.Error("a user plugin's agents drawn as roles")
	}
	if n := node("task"); n.Role != "task" || n.Crew != nil {
		t.Errorf("task agents: role %q crew %v", n.Role, n.Crew)
	}
	if n := node("tester"); !slices.Equal(n.Crew, []string{"tester", "tester-2"}) {
		t.Errorf("testers: %v", n.Crew)
	}
	edge("task", "deploy", "calls", "")
	if node("deploy").Users != nil || node(".claude/journals/").Users != nil {
		t.Error("users on a skill or a journal")
	}
	// What the texts send agents to open: the dir of a placeholder path, a note's dir.
	edge("task", ".claude/journals/", "reads", "")
	edge("tester", ".claude/journals/", "reads", "")
	if n := node(".claude/journals/"); n.Size != "2 файла, 17,0 КБ" || n.Warn != "1 файл больше 16 КБ" {
		t.Errorf("journals: %q, %q", n.Size, n.Warn)
	}
	edge("task", "~/notes/", "reads", "x.md")
	if n := node("~/notes/"); n.Warn != "правило вне репозитория" {
		t.Errorf("notes: %q", n.Warn)
	}
	if byTitle["~/beh/"] != nil {
		t.Error("a repository a role names drawn as its agent's notes")
	}
	// The projects' repositories' own rules are no part of the scheme: the agents working there read them.
	for _, title := range []string{"core/CLAUDE.md", "core/AGENTS.md", "boot/AGENTS.md", "puppet/AGENTS.md", "wt-1/CLAUDE.md"} {
		if byTitle[title] != nil {
			t.Errorf("a repository's rules drawn: %s", title)
		}
	}
	edge(".claude/settings.json", "orchestrator", "enables", "") // its folder's settings set the orchestrator's session up
	// The orchestrator's harness md, found on its own path.
	if n := node("~/.claude/CLAUDE.md"); !n.Harness || n.Sub != "Claude Code" {
		t.Errorf("the orchestrator's harness md: harness %v %q", n.Harness, n.Sub)
	}
	edge("~/proj/CLAUDE.md", "orchestrator", "", "")
	edge("orchestrator", "~"+memory, "reads", "")
}

func TestFront(t *testing.T) {
	for in, want := range map[string][]string{
		"---\nskills: [a, \"b\"]\n---\n":                      {"a", "b"},
		"---\r\nskills:\r\n  - a\r\n  - b\r\nx: 1\r\n---\r\n": {"a", "b"},
		"---\nskills: a\ndescription: skills: no\n---\n":      {"a"},
		"no frontmatter": nil,
	} {
		if got, _ := front(in); !slices.Equal(got, want) {
			t.Errorf("front(%q) = %v, want %v", in, got, want)
		}
	}
	if _, omit := front("---\nomitClaudeMd: true\n---\n"); !omit {
		t.Error("omitClaudeMd missed")
	}
}

func TestDevices(t *testing.T) {
	t.Setenv("CREW_UI_HOSTS", "")
	ago := time.Now().Add(-73 * time.Hour).UnixMilli()
	s := devices(Live{
		Dir:    t.TempDir(),
		Peers:  peer.Config{Allow: []string{"abcdef0123456789", "p1"}},
		States: []peer.State{{Dial: peer.Dial{Addr: "100.1.1.1:7879", Pub: "p1", Name: "ПК"}, Connected: true, Build: "v1"}, {Dial: peer.Dial{Addr: "100.1.1.2:7879", Pub: "p2"}, LastSync: ago}},
	})
	if len(s.Nodes) != 4 || s.byID["p1"].Sub != "100.1.1.1:7879 · v1" || s.byID["p2"].Warn != "нет связи 3 дн." || s.byID["abcdef0123456789"].Title != "abcdef01…" {
		t.Errorf("devices: %+v", s.Nodes)
	}
	// Dialed and let in: one edge with both, no way back.
	if slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.From == "p1" }) || !slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.To == "p1" && e.Label == "dial · на связи, allow" }) {
		t.Errorf("edges: %+v", s.Edges)
	}
}

// The embedded package graph is what the generator writes now: go generate
// ./internal/scheme after an import or a data file changes.
func TestCrewUpToDate(t *testing.T) {
	out := filepath.Join(t.TempDir(), "crew.json")
	if b, err := exec.Command("go", "run", "./gen", out).CombinedOutput(); err != nil {
		t.Fatalf("gen: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, crewJSON) {
		t.Fatal("crew.json is out of date: run go generate ./internal/scheme")
	}
	s := crew(t.TempDir())
	edge := func(from, to string) bool {
		return slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.From == from && e.To == to })
	}
	if s.byID["internal/api"] == nil || !edge("cmd/crew", "internal/cli") {
		t.Errorf("crew: %d nodes, %d edges", len(s.Nodes), len(s.Edges))
	}
	// Reduced: api reaches store through agent. A base stands apart, its importers its users.
	if edge("internal/api", "internal/store") || !edge("internal/agent", "internal/store") {
		t.Error("api → store kept, or agent → store lost")
	}
	if p := s.byID["internal/platform"]; p.Users == nil || !slices.Contains(*p.Users, "internal/store") || slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.To == p.ID || e.From == p.ID }) {
		t.Errorf("platform: users %v", p.Users)
	}
}

// The rules split into their groups, each a section; an edge across two groups is a link between them.
func TestRulesGrouped(t *testing.T) {
	home := resolved(t.TempDir())
	root, data := filepath.Join(home, "crew"), filepath.Join(home, ".crew")
	p := func(rel string) string { return filepath.Join(home, rel) }
	tree(t, home, map[string]string{"crew/AGENTS.md": "a", ".crew/journals/a.md": "j",
		".claude/plugins/cache/ctx/agents/crew-agent-x.md": "x", "crew/.claude/agents/crew-agent-default.md": "d", ".claude/CLAUDE.md": "h", ".claude/projects/-crew/memory/MEMORY.md": "m",
		".claude/plugins/cache/skills/audit/SKILL.md": "s", ".claude-cli/projects/-work/memory/MEMORY.md": "w",
		".crew/memory/crew/a.md": "c", ".crew/memory/ctx/b.md": "p"})
	s := newSection("rules", "Правила агентов", "", nil)
	for _, n := range []Node{
		{ID: p(".claude/CLAUDE.md"), Title: "~/.claude/CLAUDE.md", Type: "file", Harness: true},
		{ID: p("crew/AGENTS.md"), Type: "file"},
		{ID: "agent:orchestrator", Type: "agent", role: p(".claude/CLAUDE.md")},
		{ID: "plugin:crew", Type: "mod"},
		{ID: p(".crew/journals"), Type: "data"},
		{ID: "loops:ctx", Type: "data"},
		{ID: p(".claude/plugins/cache/ctx/agents/crew-agent-x.md"), Type: "file"},
		{ID: "agent:x", Type: "agent", role: p(".claude/plugins/cache/ctx/agents/crew-agent-x.md")},
		{ID: p("crew/.claude/agents/crew-agent-default.md"), Title: ".claude/agents/crew-agent-default.md", Type: "file"},
		{ID: "agent:default", Type: "agent", role: p("crew/.claude/agents/crew-agent-default.md")},
		{ID: p(".claude/projects/-crew/memory"), Type: "data"},
		{ID: p(".claude/plugins/cache/skills/audit/SKILL.md"), Type: "skill"},
		{ID: p(".claude-cli/projects/-work/memory"), Type: "data"},
		{ID: "plugin:ctx", Type: "plugin"},
		{ID: p(".crew/memory/crew"), Type: "data"},
		{ID: p(".crew/memory/ctx"), Type: "data"},
	} {
		s.add(n)
	}
	s.link(p("crew/AGENTS.md"), "agent:orchestrator", "", "")
	s.link(p(".claude/CLAUDE.md"), "agent:orchestrator", "", "")
	s.link(p(".claude/plugins/cache/ctx/agents/crew-agent-x.md"), "agent:x", "", "")
	s.link(p("crew/.claude/agents/crew-agent-default.md"), "agent:default", "", "")
	s.link("agent:x", p(".crew/journals"), "reads", "")
	s.link("agent:orchestrator", p(".claude/projects/-crew/memory"), "reads", "")
	s.link("agent:x", p(".claude-cli/projects/-work/memory"), "reads", "")
	s.link(p("crew/AGENTS.md"), "plugin:crew", "", "")
	secs, links := grouped(s, root, []string{p(".claude/plugins/cache/ctx")}, data)
	got, tiers := map[string][]string{}, []string{}
	for _, sec := range secs {
		tiers = append(tiers, fmt.Sprint(sec.ID, ":", sec.Tier))
		for _, n := range sec.Nodes {
			got[sec.ID] = append(got[sec.ID], strings.TrimPrefix(n.ID, home))
		}
	}
	if want := "harnesses:1 crew-rules:2 plugins:3"; strings.Join(tiers, " ") != want { // the harnesses, Crew under them, the plugins under it
		t.Errorf("tiers %v, want %s", tiers, want)
	}
	want := map[string][]string{
		"harnesses":  {"agent:orchestrator", "/.claude/projects/-crew/memory", "/.claude/plugins/cache/skills/audit/SKILL.md"},                                        // the orchestrator works through its harness's session; a plugin it has for every session is its
		"crew-rules": {"/crew/AGENTS.md", "plugin:crew", "/.crew/journals", "loops:ctx", "agent:default", "/.claude-cli/projects/-work/memory", "/.crew/memory/crew"}, // loops are Crew's, whatever command they run; Crew's agent, its md Crew's; the memory agents read, the orchestrator's staying the harness's
		"plugins":    {"agent:x", "plugin:ctx", "/.crew/memory/ctx"},                                                                                                  // an agent stands where its md comes from, the md in its box
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groups:\n got %v\nwant %v", got, want)
	}
	for _, sec := range secs {
		if sec.ID == "crew-rules" && (len(sec.Edges) != 1 || sec.Edges[0].To != "plugin:crew") {
			t.Errorf("Crew's own edge: %v", sec.Edges)
		}
	}
	var across []string
	for _, l := range links {
		across = append(across, l.From.Sec+">"+l.To.Sec+" "+l.Kind)
	}
	if want := []string{"crew-rules>harnesses ", "plugins>crew-rules reads", "plugins>crew-rules reads"}; !reflect.DeepEqual(across, want) {
		t.Errorf("links: %v, want %v", across, want)
	}
	for _, sec := range secs {
		for _, n := range sec.Nodes {
			if n.ID == "agent:default" && n.File != ".claude/agents/crew-agent-default.md" || n.ID == "agent:orchestrator" && n.File != "~/.claude/CLAUDE.md" {
				t.Errorf("an agent without its md: %+v", n)
			}
		}
	}
}

// A Crew role's agent is the default one with a task of its own: it stands under it, what the default's role loads and
// the default opens comes through it, the skills its text names are the default's; the plugin still brings its role.
func TestRulesInherit(t *testing.T) {
	w := &walk{Section: newSection("rules", "", "", nil)}
	for _, n := range []Node{{ID: "d.md", Type: "file"}, {ID: "agent:default", Type: "agent", Role: "default", role: "d.md"}, {ID: "x.md", Type: "file"}, {ID: "agent:x", Type: "agent", Role: "x", role: "x.md"},
		{ID: "skill:crew", Type: "skill"}, {ID: "skill:audit", Type: "skill"}, {ID: "journals", Type: "data"}, {ID: "memory/ctx", Type: "data"}, {ID: "plugin:ctx", Type: "plugin"}, {ID: "CLAUDE.md", Type: "file"}} {
		w.add(n)
	}
	for _, e := range [][3]string{{"d.md", "agent:default", ""}, {"x.md", "agent:x", ""}, {"skill:crew", "d.md", ""}, {"skill:crew", "x.md", ""}, {"plugin:ctx", "d.md", "provides"}, {"plugin:ctx", "x.md", "provides"},
		{"agent:default", "journals", "reads"}, {"agent:x", "journals", "reads"}, {"agent:x", "memory/ctx", "reads"}, {"agent:x", "skill:audit", "calls"}, {"CLAUDE.md", "agent:default", ""}, {"CLAUDE.md", "agent:x", ""}} {
		w.link(e[0], e[1], e[2], "")
	}
	w.inherit()
	var got []string
	for _, e := range w.Edges {
		got = append(got, e.From+">"+e.To+" "+e.Kind)
	}
	want := []string{"d.md>agent:default ", "x.md>agent:x ", "skill:crew>d.md ", "plugin:ctx>d.md provides", "plugin:ctx>x.md provides", "agent:default>journals reads", "agent:x>memory/ctx reads", "CLAUDE.md>agent:default ", "agent:default>skill:audit calls", "agent:default>agent:x inherits"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("edges:\n got %v\nwant %v", got, want)
	}
}

// A Crew plugin's rules for Crew's agent stand in one box under the flow that names them, and through it are in the
// agent's context from the start; what they send the agent to is the agent's. The plugin brings its agents. A file the flow names
// and the plugin lacks is drawn none.
func TestRulesPluginAddsToAgent(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	tree(t, home, map[string]string{
		"crew/AGENTS.md": "a",
		"crew/.claude/agents/crew-agent-default.md": "---\nname: crew-agent-default\nskills: [crew]\n---\nАгент.\n",
		".claude/skills/crew/SKILL.md":              "crew",
		"ctx/agents/crew-agent-x.md":                "x",
		"ctx/crew-flow.json":                        `{"agent":["rules/dev.md","rules/ops.md","rules/gone.md"]}`,
		"ctx/rules/ops.md":                          "ops",
		"ctx/rules/dev.md":                          "Тикеты — скиллом `deploy`; заметки — `~/notes/x.md`; состояния — в скилле `crew`.",
		".claude/skills/deploy/SKILL.md":            "deploy",
		"notes/x.md":                                "x",
	})
	tree(t, home, map[string]string{".claude/plugins/installed_plugins.json": fmt.Sprintf(`{"plugins":{"ctx@m":[{"scope":"local","projectPath":%q,"installPath":%q}]}}`, root, filepath.Join(home, "ctx"))})
	s := rules(root, nil, home, Live{Dir: filepath.Join(home, ".crew")})
	var got []string
	for _, e := range s.Edges {
		if f, g := s.byID[e.From], s.byID[e.To]; f.Type == "plugin" || f.Type == "config" || e.From == "agent:default" || e.To == "agent:default" {
			got = append(got, f.Title+" > "+g.Title+" "+e.Kind)
		}
	}
	slices.Sort(got)
	want := []string{".claude/agents/crew-agent-default.md > default ", "ctx > ctx/crew-flow.json provides", "ctx > x provides", "ctx/crew-flow.json > ctx/rules/dev, ops ", "ctx/crew-flow.json > default ", "default > deploy calls", "default > x inherits", "default > ~/notes/ reads"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("edges:\n got %q\nwant %q", got, want)
	}
}

// The orchestrator's box holds the md of the harness its session runs in: Codex's when Crew saw it start from codex,
// Claude Code's when nothing says.
func TestRulesOrchestratorHarness(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	tree(t, home, map[string]string{".claude/CLAUDE.md": "c", ".codex/AGENTS.md": "x", "crew/AGENTS.md": "a", ".crew/orchestrator.json": `{"session":7,"comm":"/opt/homebrew/bin/codex"}`})
	l := Live{Dir: filepath.Join(home, ".crew"), Known: func(n string) bool { return n == "orchestrator" }}
	codex, claude := filepath.Join(home, ".codex", "AGENTS.md"), filepath.Join(home, ".claude", "CLAUDE.md")
	s := rules(root, nil, home, l)
	into := func(from string) bool {
		return slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.From == from && e.To == "agent:orchestrator" })
	}
	if o := s.byID["agent:orchestrator"]; o == nil || o.role != "" || !into(codex) || into(claude) { // its harness's md a box of its own, over it
		t.Errorf("an orchestrator in Codex: %+v", o)
	}
	os.Remove(filepath.Join(home, ".crew", "orchestrator.json"))
	s = rules(root, nil, home, l)
	if !into(claude) || into(codex) {
		t.Errorf("no session known, not Claude Code's: %+v", s.Edges)
	}
	// A session on its own config folder: its md and its memory are there, not under ~/.claude.
	tree(t, home, map[string]string{".claude-cli/CLAUDE.md": "p", ".crew/orchestrator.json": `{"session":7,"comm":"claude","config":"` + filepath.Join(home, ".claude-cli") + `"}`})
	os.MkdirAll(filepath.Join(home, ".claude-cli", "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(root, "-"), "memory"), 0o755)
	s = rules(root, nil, home, l)
	if own := filepath.Join(home, ".claude-cli", "CLAUDE.md"); !into(own) || into(claude) {
		t.Errorf("a session on its own config folder: %+v", s.Edges)
	}
	if !slices.ContainsFunc(s.Nodes, func(n *Node) bool { return strings.HasPrefix(n.ID, filepath.Join(home, ".claude-cli", "projects")) }) {
		t.Error("the orchestrator's memory not under its own config folder")
	}
}

// With no CLAUDE.md beside it Claude Code reads AGENTS.md: the folder's rules load under the harness's.
func TestRulesAgentsMdAlone(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	tree(t, home, map[string]string{".claude/CLAUDE.md": "h", "crew/AGENTS.md": "a", "crew/.claude/settings.json": "{}"})
	s := rules(root, nil, home, Live{Dir: filepath.Join(home, ".crew"), Known: func(n string) bool { return n == "orchestrator" }})
	has := func(from, to, kind string) bool {
		return slices.ContainsFunc(s.Edges, func(e *Edge) bool { return e.From == from && e.To == to && e.Kind == kind })
	}
	agents := filepath.Join(root, "AGENTS.md")
	if n := s.byID[agents]; n == nil || n.Warn != "" {
		t.Fatalf("AGENTS.md: %+v", n)
	}
	if !has(agents, "agent:orchestrator", "") || !has(filepath.Join(home, ".claude", "CLAUDE.md"), "agent:orchestrator", "") {
		t.Errorf("AGENTS.md not loaded as the folder's rules: %v", s.Edges)
	}
}

// The whole scheme finds its folders once: with the orchestrator on its own config folder, a Crew plugin installed
// there stands with the plugins, and the harnesses hold only what is the harness's.
func TestBuildOneConfigFolder(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := resolved(t.TempDir())
	root, cfg := filepath.Join(home, "crew"), filepath.Join(home, ".claude-cli")
	tree(t, home, map[string]string{
		"crew/AGENTS.md":                             "a",
		".claude-cli/CLAUDE.md":                      "h",
		"ctx/agents/crew-agent-x.md":                 "x",
		"ctx/crew-flow.json":                         `{}`,
		".crew/orchestrator.json":                    `{"session":7,"comm":"claude","config":"` + cfg + `"}`,
		".claude-cli/plugins/installed_plugins.json": fmt.Sprintf(`{"plugins":{"ctx@m":[{"scope":"local","projectPath":%q,"installPath":%q}]}}`, root, filepath.Join(home, "ctx")),
	})
	s := Build(root, home, Live{Dir: filepath.Join(home, ".crew"), Known: func(n string) bool { return n == "orchestrator" }})
	in := map[string]string{}
	for _, sec := range s.Sections {
		for _, n := range sec.Nodes {
			in[n.Title] = sec.ID
		}
	}
	if in["x"] != "plugins" || in["ctx/crew-flow.json"] != "plugins" {
		t.Errorf("the plugin's agent and flow not with the plugins: %v", in)
	}
	for title, sec := range in {
		if sec == "harnesses" && title != "~/.claude-cli/CLAUDE.md" && title != "orchestrator" {
			t.Errorf("%s among the harnesses: %v", title, in)
		}
	}
}

// Nothing changed, nothing moves: with two Crew plugins their boxes changed places from one look to the next.
func TestBuildTwiceIsTheSame(t *testing.T) {
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	inst, files := map[string]any{}, map[string]string{"crew/AGENTS.md": "a"}
	for _, n := range []string{"one", "two", "three"} {
		dir := ".claude/plugins/cache/" + n
		files[dir+"/agents/crew-agent-"+n+".md"], files[dir+"/crew-flow.json"] = "x", "{}"
		inst[n+"@m"] = []any{map[string]string{"scope": "local", "projectPath": root, "installPath": filepath.Join(home, dir)}}
	}
	b, _ := json.Marshal(map[string]any{"plugins": inst})
	files[".claude/plugins/installed_plugins.json"] = string(b)
	tree(t, home, files)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	first := Build(root, home, Live{Dir: filepath.Join(home, ".crew")})
	if b, _ := json.Marshal(first); !strings.Contains(string(b), "plugin:three") {
		t.Fatalf("no plugins: %s", b)
	}
	for range 20 {
		if !reflect.DeepEqual(Build(root, home, Live{Dir: filepath.Join(home, ".crew")}), first) {
			t.Fatal("two builds of one tree differ")
		}
	}
}

// A plugin's flow that does not read (a comma too many) is no flow to Crew: no track, no pipeline, no rules for the
// agent. Its box says so; it stood as «0 шагов» with nothing wrong on it. Nor does a rule file it names and does not have
// go unsaid: the agent is sent to read it all the same.
func TestRulesWarnOfAFlowThatDoesNotRead(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	for flowFile, want := range map[string]string{`{"track":[{"step":"a"},]}`: "не читается, Crew живёт без него", `{"track":[{"step":"a"}]}`: "", `{"agent":["rules/a.md","rules/gone.md"]}`: "нет файла rules/gone.md"} {
		tree(t, home, map[string]string{"crew/AGENTS.md": "a", "ctx/agents/crew-agent-x.md": "x", "ctx/rules/a.md": "a", "ctx/crew-flow.json": flowFile,
			".claude/plugins/installed_plugins.json": fmt.Sprintf(`{"plugins":{"ctx@m":[{"scope":"local","projectPath":%q,"installPath":%q}]}}`, root, filepath.Join(home, "ctx"))})
		s := rules(root, nil, home, Live{Dir: filepath.Join(home, ".crew")})
		if n := s.byID[filepath.Join(home, "ctx", "crew-flow.json")]; n == nil || n.Warn != want {
			t.Errorf("the flow %s: %+v, want the warning %q", flowFile, n, want)
		}
	}
}

// A config folder whose plugins are a link to another's (two config folders sharing them): a Crew plugin's role is its
// agent's box alone. Its md stood beside it as well, the original of a link nobody made.
func TestRulesPluginBehindALink(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := resolved(t.TempDir())
	root, cfg := filepath.Join(home, "crew"), filepath.Join(home, ".claude-cli")
	tree(t, home, map[string]string{
		"crew/AGENTS.md":                       "a",
		".claude/plugins/ctx/crew-flow.json":   `{"agent":["rules/a.md"]}`,
		".claude/plugins/ctx/rules/a.md":       "rule",
		".claude/plugins/ctx/agents/helper.md": "helper",
		".claude-cli/plugins":                  "->.claude/plugins",
		".crew/orchestrator.json":              fmt.Sprintf(`{"session":7,"comm":"claude","config":%q}`, cfg),
	})
	tree(t, home, map[string]string{".claude/plugins/installed_plugins.json": fmt.Sprintf(`{"plugins":{"ctx@m":[{"scope":"local","projectPath":%q,"installPath":%q}]}}`, root, filepath.Join(cfg, "plugins", "ctx"))})
	s := Build(root, home, Live{Dir: filepath.Join(home, ".crew")})
	var got []string
	for _, sec := range s.Sections {
		if sec.ID == "plugins" {
			for _, n := range sec.Nodes {
				got = append(got, n.Title)
			}
		}
	}
	if want := []string{"helper", "ctx", "ctx/crew-flow.json"}; !slices.Equal(got, want) {
		t.Errorf("the plugin's boxes %q, want %q", got, want)
	}
}

// The orchestrator's lines are what its harness reads in Crew's folder: Codex AGENTS.md alone, Beholder both files, and
// neither Claude Code's settings nor its memory. In Codex it was drawn on CLAUDE.md, under Claude Code's settings.
func TestRulesOrchestratorReads(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	for comm, want := range map[string][]string{
		"claude":   {"~/.claude/CLAUDE.md", "~/crew/CLAUDE.md", ".claude/settings.json", "memory"},
		"codex":    {"~/.codex/AGENTS.md", "~/crew/AGENTS.md"},
		"Beholder": {"~/.agents/AGENTS.md", "~/crew/AGENTS.md", "~/crew/CLAUDE.md"},
	} {
		home := resolved(t.TempDir())
		root := filepath.Join(home, "crew")
		tree(t, home, map[string]string{"crew/AGENTS.md": "a", "crew/CLAUDE.md": "c", "crew/.claude/settings.json": "{}", ".claude/CLAUDE.md": "h", ".codex/AGENTS.md": "h", ".agents/AGENTS.md": "h",
			".claude/projects/" + regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(root, "-") + "/memory/MEMORY.md": "m", ".crew/orchestrator.json": `{"session":7,"comm":"` + comm + `"}`})
		s := rules(root, nil, home, Live{Dir: filepath.Join(home, ".crew"), Known: func(n string) bool { return n == "orchestrator" }})
		var got []string
		for _, e := range s.Edges {
			if e.To == "agent:orchestrator" {
				got = append(got, s.byID[e.From].Title)
			} else if e.From == "agent:orchestrator" {
				got = append(got, filepath.Base(e.To))
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("an orchestrator in %s has %q, want %q", comm, got, want)
		}
	}
}

// Two Crew plugins may each bring a builder: two agents to Claude Code, one:… and two:…, each on its own md. One box
// stood for both, on the first's md and with the second's drawn into it. The user's agent under the project's of its
// name is read by nobody.
func TestRulesRolesOfOneName(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	files := map[string]string{"crew/AGENTS.md": "a", "crew/.claude/agents/helper.md": "the project's", ".claude/agents/helper.md": "the user's"}
	inst := map[string]any{}
	for _, n := range []string{"one", "two"} {
		files[n+"/agents/crew-agent-builder.md"] = "---\nname: crew-agent-builder\n---\nOf " + n + "."
		inst[n+"@m"] = []any{map[string]string{"scope": "local", "projectPath": root, "installPath": filepath.Join(home, n)}}
	}
	b, _ := json.Marshal(map[string]any{"plugins": inst})
	files[".claude/plugins/installed_plugins.json"] = string(b)
	tree(t, home, files)
	s := Build(root, home, Live{Dir: filepath.Join(home, ".crew")})
	got := map[string]string{}
	for _, sec := range s.Sections {
		for _, n := range sec.Nodes {
			if n.Type == "agent" || strings.HasSuffix(n.Title, ".md") {
				got[n.Title] = n.File + " " + n.Role
			}
		}
	}
	want := map[string]string{"~/crew/AGENTS.md": " ", "helper": ".claude/agents/helper.md ", "builder": "one/agents/crew-agent-builder.md builder", "two:builder": "two/agents/crew-agent-builder.md builder"}
	if !maps.Equal(got, want) {
		t.Errorf("the agents and their md: %q, want %q", got, want)
	}
}

// Skills of two Crew plugins by one name are two skills, <plugin>:<name>: a role has its own plugin's, the orchestrator
// loads every plugin's crew-context. All of them were the first plugin's, and a name with its plugin before it was
// «не найден» though Claude Code finds it.
func TestRulesSkillsOfOneName(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	files, inst := map[string]string{"crew/AGENTS.md": "Load the skill `crew-context`."}, map[string]any{}
	for _, n := range []string{"one", "two"} {
		files[n+"/agents/crew-agent-"+n+".md"] = "---\nname: crew-agent-" + n + "\nskills: [base, " + n + ":own]\n---\nThe skill `run`, and the skill `" + n + ":tell`."
		for _, s := range []string{"base", "own", "run", "tell", "crew-context"} {
			files[n+"/skills/"+s+"/SKILL.md"] = s + " of " + n
		}
		inst[n+"@m"] = []any{map[string]string{"scope": "local", "projectPath": root, "installPath": filepath.Join(home, n)}}
	}
	b, _ := json.Marshal(map[string]any{"plugins": inst})
	files[".claude/plugins/installed_plugins.json"] = string(b)
	tree(t, home, files)
	s := rules(root, nil, home, Live{Dir: filepath.Join(home, ".crew"), Known: func(n string) bool { return n == "orchestrator" }})
	var got []string
	short := func(id string) string {
		id = strings.TrimPrefix(filepath.ToSlash(id), filepath.ToSlash(home)+"/")
		return strings.TrimSuffix(strings.Replace(id, "/skills/", ":", 1), "/SKILL.md")
	}
	for _, e := range s.Edges {
		if to := s.byID[e.To]; to.Type == "skill" && e.Kind == "calls" || s.byID[e.From].Type == "skill" {
			got = append(got, short(e.From)+" → "+short(e.To))
		}
	}
	slices.Sort(got)
	want := []string{
		"agent:one → one:run", "agent:one → one:tell", "agent:orchestrator → one:crew-context", "agent:orchestrator → two:crew-context", "agent:two → two:run", "agent:two → two:tell",
		"one:base → one/agents/crew-agent-one.md", "one:own → one/agents/crew-agent-one.md", "two:base → two/agents/crew-agent-two.md", "two:own → two/agents/crew-agent-two.md",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the skills go\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, n := range s.Nodes {
		if n.Warn != "" || n.Type == "skill" && strings.Contains(n.Title, ":") {
			t.Errorf("%s %q: %s", n.ID, n.Title, n.Warn)
		}
	}
}

// Claude Code takes a file named by @ in from anywhere in a line, and none named in code. The scheme saw only one a
// line began with, and what «See @docs/style.md» brings into every session was not on it.
func TestRulesImports(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	tree(t, home, map[string]string{"crew/AGENTS.md": "@first.md\nSee @docs/style.md and @~/own.md first, @gone.md, mail a@first.md.\nNot `see @tick.md` nor\n```\n@block.md\n```\n",
		"crew/first.md": "f", "crew/docs/style.md": "s", "own.md": "o", "crew/tick.md": "t", "crew/block.md": "b"})
	s := rules(root, nil, home, Live{Dir: filepath.Join(home, ".crew")})
	var got []string
	for _, e := range s.Edges {
		if e.Kind == "import" && e.To == filepath.Join(root, "AGENTS.md") {
			got = append(got, s.byID[e.From].Title)
		}
	}
	if want := []string{"~/crew/first.md", "docs/style.md", "~/own.md"}; !slices.Equal(got, want) {
		t.Errorf("AGENTS.md takes in %q, want %q", got, want)
	}
}

// CLAUDE.md or AGENTS.md is not all Claude Code reads into a session: the folders of rules, the local file, the one in
// .claude and those of the folders above come with it. The scheme had none of them.
func TestRulesBesideTheProjects(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "lab", "crew")
	files := map[string]string{
		"lab/crew/AGENTS.md": "a", "lab/crew/CLAUDE.local.md": "l", "lab/crew/.claude/CLAUDE.md": "c", "lab/CLAUDE.md": "above",
		"lab/crew/.claude/rules/go.md": "g", "lab/crew/.claude/rules/web/css.md": "w", "lab/crew/.claude/rules/some.md": "---\npaths: x\n---\nr", "lab/crew/.claude/rules/x.txt": "no",
		".claude/rules/mine.md": "m", ".claude/CLAUDE.md": "->lab/own.md", "lab/own.md": "h",
	}
	tree(t, home, files)
	known := func(n string) bool { return n == "orchestrator" }
	into := func(l Live) []string {
		s := rules(root, nil, home, l)
		var got []string
		for _, e := range s.Edges {
			if e.To == filepath.Join(root, "AGENTS.md") {
				got = append(got, strings.TrimSpace(s.byID[e.From].Title+" "+s.byID[e.From].Sub))
			}
		}
		slices.Sort(got)
		return got
	}
	want := []string{".claude/CLAUDE.md", ".claude/rules/ 2 файла · 0,0 КБ", "~/.claude/rules/ 1 файл · 0,0 КБ", "~/lab/CLAUDE.md", "~/lab/crew/CLAUDE.local.md"}
	if got := into(Live{Dir: filepath.Join(home, ".crew"), Known: known}); !slices.Equal(got, want) {
		t.Errorf("with AGENTS.md come %q, want %q", got, want)
	}
	tree(t, home, map[string]string{"codex/orchestrator.json": `{"session":7,"comm":"codex"}`})
	if got := into(Live{Dir: filepath.Join(home, "codex"), Known: known}); got != nil {
		t.Errorf("Codex reads none of them: %q", got)
	}
}

// A plugin installed for another folder brings nothing here: a role that preloads its skill starts without it, and the
// scheme drew the skill in the role's context.
func TestRulesPluginOfAnotherFolder(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := resolved(t.TempDir())
	root := filepath.Join(home, "crew")
	tree(t, home, map[string]string{"crew/AGENTS.md": "a", "crew/.claude/agents/helper.md": "---\nskills: [mine, theirs]\n---\n", "mine/skills/mine/SKILL.md": "m", "theirs/skills/theirs/SKILL.md": "t"})
	b, _ := json.Marshal(map[string]any{"plugins": map[string]any{
		"mine@m":   []any{map[string]string{"scope": "user", "installPath": filepath.Join(home, "mine")}},
		"theirs@m": []any{map[string]string{"scope": "local", "projectPath": filepath.Join(home, "work"), "installPath": filepath.Join(home, "theirs")}},
	}})
	tree(t, home, map[string]string{".claude/plugins/installed_plugins.json": string(b)})
	s := rules(root, nil, home, Live{Dir: filepath.Join(home, ".crew")})
	if n := s.byID[filepath.Join(root, ".claude", "agents", "helper.md")]; n == nil || n.Warn != "скилл theirs не найден" {
		t.Errorf("a role with a skill of another folder's plugin: %+v", n)
	}
}
