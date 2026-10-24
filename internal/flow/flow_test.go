package flow

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoad(t *testing.T) {
	cfg := t.TempDir()
	plug := filepath.Join(cfg, "cache", "ctx")
	os.MkdirAll(filepath.Join(cfg, "plugins"), 0o755)
	os.MkdirAll(plug, 0o755)
	os.WriteFile(filepath.Join(cfg, "plugins", "installed_plugins.json"), []byte(`{"plugins":{"ctx@m":[{"installPath":"`+plug+`"},{"installPath":"`+plug+`"}],"none@m":[{"installPath":"/nowhere"}]}}`), 0o644)
	os.WriteFile(filepath.Join(plug, File), []byte(`{"track":[{"step":"ai","label":{"ru":"ИИ-аудит"}},{"step":"e2e"}],"pipeline":[{"room":"e2e","step":"e2e","responsible":"tester"}],"clears":["ai"]}`), 0o644)
	f := Load(cfg)
	if len(f.Track) != 2 || len(f.Pipeline) != 1 || f.Pipeline[0].Responsible != "tester" || len(f.Clears) != 1 {
		t.Fatalf("flow %+v", f)
	}
	if f.Label("ai", "ru") != "ИИ-аудит" || f.Label("ai", "en") != "ai" || f.Label("e2e", "ru") != "e2e" {
		t.Error("labels")
	}
	if g := Load(t.TempDir()); len(g.Track) != 0 || g.Track == nil {
		t.Errorf("no plugin: %+v", g)
	}
}
