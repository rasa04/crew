package flow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoad(t *testing.T) {
	cfg := t.TempDir()
	plug := filepath.Join(cfg, "cache", "ctx")
	os.MkdirAll(filepath.Join(cfg, "plugins"), 0o755)
	os.MkdirAll(plug, 0o755)
	os.WriteFile(filepath.Join(cfg, "plugins", "installed_plugins.json"), []byte(`{"plugins":{"ctx@m":[{"installPath":"`+plug+`"},{"installPath":"`+plug+`"}],"none@m":[{"installPath":"/nowhere"}]}}`), 0o644)
	os.MkdirAll(filepath.Join(plug, ".claude-plugin"), 0o755)
	os.MkdirAll(filepath.Join(plug, "agents"), 0o755)
	os.WriteFile(filepath.Join(plug, "agents", "crew-agent-auditor.md"), nil, 0o644)
	os.WriteFile(filepath.Join(plug, "agents", "crew-agent-tester.md"), []byte("---\nname: crew-agent-tester\nmodel: claude-sonnet-5-5\neffort: high\nautoCompactWindow: 300000\n---\nmodel: not this\n"), 0o644)
	os.WriteFile(filepath.Join(plug, "agents", "helper.md"), nil, 0o644)
	os.WriteFile(filepath.Join(plug, ".claude-plugin", "plugin.json"), []byte(`{"name":"ctx","version":"1.2.3"}`), 0o644)
	os.WriteFile(filepath.Join(plug, File), []byte(`{"roles":[{"role":"tester","label":{"ru":"тестер"},"many":{"ru":"тестеры"}}],"settings":[{"key":"testers","role":"tester","fields":[{"key":"login","env":"E2E_LOGIN"},{"key":"password","secret":true}]}],"track":[{"step":"ai","label":{"ru":"ИИ-аудит"}},{"step":"e2e"}],"pipeline":[{"room":"e2e","step":"e2e","responsible":"tester"}],"says":{"ai":{"ok":{"words":{"ru":"ИИ ок"}}}},"connections":[{"name":"Jira","secrets":[{"env":"FLOW_TEST_TOKEN","file":".tok"}]}],"agent":["rules/track.md"],"resources":["main4"],"skills":["stand-reload"]}`), 0o644)
	f := Load(cfg)
	if len(f.Track) != 2 || len(f.Pipeline) != 1 || f.Pipeline[0].Responsible != "tester" || f.Says["ai"]["ok"].Words["ru"] != "ИИ ок" || len(f.Connect) != 1 {
		t.Fatalf("flow %+v", f)
	}
	if want := []string{filepath.Join(plug, "rules", "track.md")}; !slices.Equal(f.Agent, want) { // the plugin's rules for Crew's agent, where it is installed
		t.Errorf("agent %v, want %v", f.Agent, want)
	}
	if len(f.Plugins) != 1 || f.Plugins[0].Name != "ctx" || f.Plugins[0].Version != "1.2.3" || len(f.Plugins[0].Settings) != 1 || !slices.Equal(f.Plugins[0].Roles, []string{"tester", "auditor"}) || len(f.Plugins[0].Words) != 1 || f.Plugins[0].Words[0].Many["ru"] != "тестеры" || f.Plugins[0].Starts["tester"] != (RoleStart{"claude-sonnet-5-5", "high", 300000}) ||
		!slices.Equal(f.Plugins[0].Resources, []string{"main4"}) || !slices.Equal(f.Plugins[0].Skills, []string{"stand-reload"}) { // its settings under it, once; its roles by its agents' files, in its flow's order
		t.Errorf("plugins %+v", f.Plugins)
	}
	g := f.Guest() // a share link's reader: the track and its words, nothing of this device
	if len(g.Track) != 2 || g.Says["ai"]["ok"].Words["ru"] != "ИИ ок" || len(g.Pipeline) != 1 || g.Pipeline[0] != (Pipe{Step: "e2e"}) ||
		len(g.Connect) != 0 || len(g.Agent) != 0 || len(g.Plugins) != 1 || !slices.Equal(g.Plugins[0].Roles, []string{"tester", "auditor"}) || g.Plugins[0].Words[0].Many["ru"] != "тестеры" ||
		len(g.Plugins[0].Settings) != 0 || len(g.Plugins[0].Starts) != 0 || len(g.Plugins[0].Resources) != 0 || len(g.Plugins[0].Skills) != 0 || g.Plugins[0].Version != "" {
		t.Errorf("guest flow %+v", g)
	}
	if b, _ := json.Marshal(g); bytes.Contains(b, []byte(plug)) || bytes.Contains(b, []byte("FLOW_TEST_TOKEN")) || bytes.Contains(b, []byte("main4")) || bytes.Contains(b, []byte("null")) {
		t.Errorf("guest flow tells of this device, or holds a null the page would trip on: %s", b)
	}
	if s, ok := f.Setting("testers"); !ok || s.Role != "tester" || !s.Fields[1].Secret {
		t.Errorf("setting %+v %v", s, ok)
	}
	if _, ok := f.Setting("nope"); ok {
		t.Error("a setting no plugin brings")
	}
	if f.Label("ai", "ru") != "ИИ-аудит" || f.Label("ai", "en") != "ai" || f.Label("e2e", "ru") != "e2e" {
		t.Error("labels")
	}
	home := t.TempDir()
	if f.Connect[0].Ready(home) {
		t.Error("no token, yet ready")
	}
	os.WriteFile(filepath.Join(home, ".tok"), []byte("t\n"), 0o600)
	if !f.Connect[0].Ready(home) {
		t.Error("a token in its file, not ready")
	}
	if g := Load(t.TempDir()); len(g.Track) != 0 || g.Track == nil || g.Agent == nil || g.Plugins == nil {
		t.Errorf("no plugin: %+v", g)
	}
}

// A plugin's file without a list of its own (a typo in its key): Crew's page drew nothing at all on the null in its place.
func TestLeftOutListsAreEmpty(t *testing.T) {
	cfg := t.TempDir()
	os.MkdirAll(filepath.Join(cfg, "plugins"), 0o755)
	os.WriteFile(filepath.Join(cfg, "plugins", "installed_plugins.json"), []byte(`{"plugins":{"p@m":[{"installPath":"`+cfg+`"}]}}`), 0o644)
	os.WriteFile(filepath.Join(cfg, File), []byte(`{"track":[{"step":"mr"}],"together":[{"step":["mr"]}],"settings":[{"key":"k","role":"tester"}]}`), 0o644)
	if f := Load(cfg); f.Together[0].Steps == nil || f.Plugins[0].Settings[0].Fields == nil {
		t.Errorf("flow %+v", f)
	}
}

func TestOwnStart(t *testing.T) {
	repo, config := t.TempDir(), t.TempDir()
	if s := OwnStart(config).Starts["default"]; s.Context != 0 { // no skill linked: nothing known
		t.Fatalf("no link: %+v", s)
	}
	os.MkdirAll(filepath.Join(repo, ".claude", "agents"), 0o755)
	os.MkdirAll(filepath.Join(repo, "skill"), 0o755)
	os.WriteFile(filepath.Join(repo, ".claude", "agents", "crew-agent-default.md"), []byte("---\nname: x\neffort: high\nautoCompactWindow: 300000\n---\nbody"), 0o644)
	os.MkdirAll(filepath.Join(config, "skills"), 0o755)
	if err := os.Symlink(filepath.Join(repo, "skill"), filepath.Join(config, "skills", "crew")); err != nil {
		t.Fatal(err)
	}
	if s := OwnStart(config).Starts["default"]; s.Context != 300000 || s.Effort != "" {
		t.Fatalf("the window alone, from the file: %+v", s)
	}
}
