package agent

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestTestUsers(t *testing.T) {
	dir := t.TempDir()
	login, pass, acc := "e2e-1@x.ru", "it's s3cret", "acme 12345678"
	if _, err := SetTestUser(dir, "tester", map[string]*string{"login": &login, "password": &pass, "account": &acc}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(testUsersPath(dir)); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 { // Windows has no such bits
		t.Errorf("readable by others: %v", fi.Mode())
	}
	m := LoadTestUsers(dir)
	if seen := TestUsersSeen(m)["tester"]; seen["password"] != true || seen["login"] != login || strings.Contains(strings.Join([]string{seen["login"].(string), seen["note"].(string)}, ""), pass) {
		t.Errorf("the page saw %v", seen)
	}
	env, err := TestUserEnv("tester", m["tester"])
	if err != nil || env != `export E2E_LOGIN='e2e-1@x.ru' E2E_PASSWORD='it'\''s s3cret' E2E_ACCOUNT='acme 12345678'` {
		t.Errorf("env: %s %v", env, err)
	}
	if runtime.GOOS != "windows" { // eval'd, it reaches the tool the shell runs next, not only the shell
		out, err := exec.Command("sh", "-c", `eval "$0"; sh -c 'printf %s "$E2E_PASSWORD"'`, env).Output()
		if err != nil || string(out) != pass {
			t.Errorf("the tool after eval got %q %v", out, err)
		}
	}
	if _, err := TestUserEnv("tester-2", m["tester-2"]); err == nil {
		t.Error("a tester with no user got an env")
	}
	empty := ""
	if m, _ := SetTestUser(dir, "tester", map[string]*string{"login": &empty, "password": &empty, "account": &empty}); len(m) != 0 {
		t.Errorf("a tester with nothing stayed: %v", m)
	}
	if _, err := SetTestUser(dir, "no such/name", map[string]*string{"login": &login}); err == nil {
		t.Error("a bad name was taken")
	}
}
