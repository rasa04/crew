package agent

// Test users the testers sign in as on a stand: one each, so they test side
// by side. Kept per device beside the other settings, never synced and never
// written to a room. The page sets them and sees no password; an agent's
// shell reads them whole over the local socket.

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
)

type TestUser struct {
	Login    string `json:"login,omitempty"`
	Password string `json:"password,omitempty"`
	Account  string `json:"account,omitempty"` // the account, and stand, the user is in
	Note     string `json:"note,omitempty"`
}

func testUsersPath(dir string) string { return filepath.Join(dir, "testers.json") }

func LoadTestUsers(dir string) map[string]TestUser {
	m := map[string]TestUser{}
	platform.LoadJSON(testUsersPath(dir), &m)
	return m
}

// SetTestUser changes the fields given; nil leaves one, empty takes it off,
// and a tester left with nothing goes.
func SetTestUser(dir, name string, f map[string]*string) (map[string]TestUser, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m := LoadTestUsers(dir)
	if !fold.NameRe.MatchString(name) {
		return m, fmt.Errorf("bad tester name %q", name)
	}
	u := m[name]
	for k, p := range map[string]*string{"login": &u.Login, "password": &u.Password, "account": &u.Account, "note": &u.Note} {
		if v := f[k]; v != nil {
			if len(*v) > 300 {
				return m, fmt.Errorf("%s: 300 characters at most", k)
			}
			*p = strings.TrimSpace(*v)
		}
	}
	if u == (TestUser{}) {
		delete(m, name)
	} else {
		m[name] = u
	}
	return m, platform.SaveJSON(testUsersPath(dir), m)
}

// TestUsersSeen: what the page gets — whether a password is set, not the password.
func TestUsersSeen(m map[string]TestUser) map[string]map[string]any {
	out := map[string]map[string]any{}
	for n, u := range m {
		out[n] = map[string]any{"login": u.Login, "account": u.Account, "note": u.Note, "password": u.Password != ""}
	}
	return out
}

// TestUserEnv: the user as shell assignments, for eval in an agent's shell,
// so the password reaches the tool and not the conversation.
func TestUserEnv(name string, u TestUser) (string, error) {
	if u.Login == "" {
		return "", errors.New(name + " has no test user yet: crew tester " + name + " login=… password=… account=…")
	}
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	return fmt.Sprintf("export E2E_LOGIN=%s E2E_PASSWORD=%s E2E_ACCOUNT=%s", q(u.Login), q(u.Password), q(u.Account)), nil // exported: the tool run next reads them
}

func TesterNames(m map[string]TestUser) []string { return slices.Sorted(maps.Keys(m)) }
