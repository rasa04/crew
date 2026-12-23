package agent

// What a plugin's settings hold on this device, a file each under settings/:
// a record of the setting's fields for each agent of its role (flow.Setting
// says which). Kept per device beside the other settings, never synced and
// never written to a room. The page sets them and sees no secret; an agent's
// shell reads them whole over the local socket.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
)

// Records: an agent's values of a setting, by field.
type Records map[string]map[string]string

func settingPath(dir, key string) string { return filepath.Join(dir, "settings", key+".json") }

func LoadSetting(dir, key string) (Records, error) {
	m := Records{}
	if !fold.NameRe.MatchString(key) {
		return m, nil
	}
	err := platform.ReadJSON(settingPath(dir, key), &m)
	return m, err
}

// SetRecord changes the fields given; nil leaves one, empty takes it off,
// and an agent left with nothing goes.
func SetRecord(dir string, s flow.Setting, name string, f map[string]*string) (Records, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m, err := LoadSetting(dir, s.Key)
	if err != nil {
		return m, err
	}
	if !fold.NameRe.MatchString(s.Key) || !fold.NameRe.MatchString(name) {
		return m, fmt.Errorf("bad name %q", name)
	}
	r := map[string]string{}
	for k, v := range m[name] {
		r[k] = v
	}
	for k, v := range f {
		if !slices.ContainsFunc(s.Fields, func(x flow.Field) bool { return x.Key == k }) {
			return m, fmt.Errorf("%s has no field %s", s.Key, k)
		}
		switch {
		case v == nil:
		case len(*v) > 300:
			return m, fmt.Errorf("%s: 300 characters at most", k)
		case strings.TrimSpace(*v) == "":
			delete(r, k)
		default:
			r[k] = strings.TrimSpace(*v)
		}
	}
	if len(r) == 0 {
		delete(m, name)
	} else {
		m[name] = r
	}
	os.MkdirAll(filepath.Dir(settingPath(dir, s.Key)), 0o700)
	return m, platform.SaveJSON(settingPath(dir, s.Key), m)
}

// Seen: what the page gets — whether a secret is set, not the secret.
func Seen(s flow.Setting, m Records) map[string]map[string]any {
	out := map[string]map[string]any{}
	for n, r := range m {
		out[n] = map[string]any{}
		for _, f := range s.Fields {
			if f.Secret {
				out[n][f.Key] = r[f.Key] != ""
			} else if v, ok := r[f.Key]; ok {
				out[n][f.Key] = v
			}
		}
	}
	return out
}

// Env: an agent's record as shell assignments, for eval in its shell, so a
// secret reaches the tool and not the conversation.
func Env(s flow.Setting, name string, r map[string]string) (string, error) {
	if len(r) == 0 {
		return "", errors.New(name + " has nothing in " + s.Key + " yet: crew setting " + s.Key + " " + name + " field=…")
	}
	q := func(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }
	var out []string
	for _, f := range s.Fields {
		if f.Env != "" && r[f.Key] != "" { // one not set leaves what the shell has
			out = append(out, f.Env+"="+q(r[f.Key]))
		}
	}
	if len(out) == 0 { // a bare export would print the whole environment, tokens and all
		return "", errors.New(name + " has no field of " + s.Key + " a shell variable takes")
	}
	return "export " + strings.Join(out, " "), nil // exported: the tool run next reads them
}
