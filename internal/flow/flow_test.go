package flow

import (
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
	os.WriteFile(filepath.Join(plug, File), []byte(`{"track":[{"step":"ai","label":{"ru":"ИИ-аудит"}},{"step":"e2e"}],"pipeline":[{"room":"e2e","step":"e2e","responsible":"tester"}],"says":{"ai":{"ok":{"words":{"ru":"ИИ ок"}}}},"connections":[{"name":"Jira","secrets":[{"env":"FLOW_TEST_TOKEN","file":".tok"}]}],"agent":["rules/track.md"]}`), 0o644)
	f := Load(cfg)
	if len(f.Track) != 2 || len(f.Pipeline) != 1 || f.Pipeline[0].Responsible != "tester" || f.Says["ai"]["ok"].Words["ru"] != "ИИ ок" || len(f.Connect) != 1 {
		t.Fatalf("flow %+v", f)
	}
	if want := []string{filepath.Join(plug, "rules", "track.md")}; !slices.Equal(f.Agent, want) { // the plugin's rules for Crew's agent, where it is installed
		t.Errorf("agent %v, want %v", f.Agent, want)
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
	if g := Load(t.TempDir()); len(g.Track) != 0 || g.Track == nil || g.Agent == nil {
		t.Errorf("no plugin: %+v", g)
	}
}
