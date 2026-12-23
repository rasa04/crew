package agent

import (
	"os"
	"os/exec"
	"runtime"
	"testing"

	"github.com/rasa04/crew/internal/flow"
)

func TestSettings(t *testing.T) {
	dir := t.TempDir()
	s := flow.Setting{Key: "testers", Role: "tester", Fields: []flow.Field{{Key: "login", Env: "E2E_LOGIN"}, {Key: "password", Env: "E2E_PASSWORD", Secret: true}, {Key: "account", Env: "E2E_ACCOUNT"}}}
	login, pass, acc := "e2e-1@x.ru", "it's s3cret", "acme 12345678"
	if _, err := SetRecord(dir, s, "tester", map[string]*string{"login": &login, "password": &pass, "account": &acc}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(settingPath(dir, "testers")); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 { // Windows has no such bits
		t.Errorf("readable by others: %v", fi.Mode())
	}
	m, _ := LoadSetting(dir, "testers")
	if seen := Seen(s, m)["tester"]; seen["password"] != true || seen["login"] != login || seen["account"] != acc {
		t.Errorf("the page saw %v", seen)
	}
	env, err := Env(s, "tester", m["tester"])
	if err != nil || env != `export E2E_LOGIN='e2e-1@x.ru' E2E_PASSWORD='it'\''s s3cret' E2E_ACCOUNT='acme 12345678'` {
		t.Errorf("env: %s %v", env, err)
	}
	if runtime.GOOS != "windows" { // eval'd, it reaches the tool the shell runs next, not only the shell
		out, err := exec.Command("sh", "-c", `eval "$0"; sh -c 'printf %s "$E2E_PASSWORD"'`, env).Output()
		if err != nil || string(out) != pass {
			t.Errorf("the tool after eval got %q %v", out, err)
		}
	}
	if _, err := Env(s, "tester-2", m["tester-2"]); err == nil {
		t.Error("an agent with nothing set got an env")
	}
	if _, err := SetRecord(dir, s, "tester", map[string]*string{"color": &login}); err == nil {
		t.Error("a field the setting has not was taken")
	}
	empty := ""
	if m, _ := SetRecord(dir, s, "tester", map[string]*string{"login": &empty, "password": &empty, "account": &empty}); len(m) != 0 {
		t.Errorf("an agent with nothing stayed: %v", m)
	}
	if _, err := SetRecord(dir, s, "no such/name", map[string]*string{"login": &login}); err == nil {
		t.Error("a bad name was taken")
	}
	if _, err := SetRecord(dir, flow.Setting{Key: "../x", Fields: s.Fields}, "tester", map[string]*string{"login": &login}); err == nil {
		t.Error("a key out of settings/ was taken")
	}
}

// Settings that cannot be read right now are an error, not the defaults: the next save would write those over the rest.
func TestUnreadableSettingsAreKept(t *testing.T) {
	dir := t.TempDir()
	s := flow.Setting{Key: "testers", Role: "tester", Fields: []flow.Field{{Key: "login"}}}
	login := "e2e-1@x.ru"
	if _, err := SavePrefs(dir, Prefs{Off: map[string][]string{"tester": {"WebFetch"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := SetRecord(dir, s, "tester", map[string]*string{"login": &login}); err != nil {
		t.Fatal(err)
	}
	files := []string{agentPrefsPath(dir), settingPath(dir, "testers")}
	for _, p := range files {
		os.Chmod(p, 0)
		if b, err := os.ReadFile(p); err == nil {
			t.Skipf("a file with no rights still reads here: %d bytes", len(b))
		}
	}
	if _, err := SavePrefs(dir, Prefs{Model: "sonnet"}); err == nil {
		t.Error("a model went over preferences it could not read")
	}
	if _, err := SetRecord(dir, s, "tester-2", map[string]*string{"login": &login}); err == nil {
		t.Error("a record went over records it could not read")
	}
	for _, p := range files {
		os.Chmod(p, 0o600)
	}
	if p := prefsOf(dir); len(p.Off["tester"]) != 1 {
		t.Errorf("agents.json holds %+v", p)
	}
	if m, _ := LoadSetting(dir, "testers"); m["tester"]["login"] != login {
		t.Errorf("testers.json holds %v", m)
	}
}
