package api

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store"
)

var fuzzRoutes = []string{
	"GET /api/loops", "POST /api/loop/cmd", "POST /api/loop/stop", "GET /api/people", "POST /api/people", "POST /api/drop", "GET /api/mcp", "GET /api/agents", "POST /api/agents",
	"GET /api/harness", "POST /api/harness", "GET /api/busy", "POST /api/asking", "POST /api/busy", "POST /api/join", "POST /api/unlisten", "POST /api/name", "GET /api/shares",
	"GET /api/whoami", "GET /api/account", "POST /api/account", "POST /api/account/revoke", "POST /api/passkey/begin", "POST /api/passkey", "POST /api/passkey/remove", "GET /api/flow",
	"GET /api/rights", "POST /api/rights", "GET /api/connections", "GET /api/settings", "POST /api/settings", "GET /api/rooms", "GET /api/asks", "GET /api/room", "GET /api/thread",
	"GET /api/search", "POST /api/blob", "GET /api/blob/x", "GET /api/scheme", "POST /api/leave", "POST /api/post", "GET /api/wait", "POST /api/heard", "GET /", "GET /r1", "GET /api/peers",
}

// fuzzKeys: the names of what the routes read.
var fuzzKeys = []string{"as", "room", "kind", "body", "name", "names", "user", "password", "old", "id", "for", "hours", "fields", "key", "session", "model", "effort", "skill", "card", "lease", "display", "role", "gender", "avatar",
	"cmd", "text", "to", "ask", "tokens", "window", "transcript", "once", "tools", "efforts", "models", "after", "limit", "timeout", "q", "root", "at", "minWindow", "roles", "about", "file", "acks", "agents", "ctx", "until", "path"}

func (d *dice) str() string {
	return pick(d, "", "bot", "r1", "alice", "x", "constructor", "-1", "99999999999999999999", "1e309", "NaN", "‮", "\xff", "a/../../b", "all", strings.Repeat("ы", 3000), "@bot hi", "*", "[", "opus", "auto:/nowhere", "msg", "card", "ask", "00:00", strings.Repeat("a", 64))
}

// value: any JSON, an object's keys those the daemon knows.
func (d *dice) value(deep int) any {
	switch d.n(12) {
	case 0:
		return nil
	case 1:
		return pick[any](d, 0, -1, 1e300, int64(1)<<62, 1.5, 40, 1e-300)
	case 2:
		return d.n(2) == 0
	case 3, 4:
		out := []any{}
		for range d.n(4) {
			if deep > 0 {
				out = append(out, d.value(deep-1))
			}
		}
		return out
	case 5, 6, 7:
		out := map[string]any{}
		for range d.n(6) {
			if deep > 0 {
				out[pick(d, append(slices.Clone(fuzzKeys), d.str())...)] = d.value(deep - 1)
			}
		}
		return out
	}
	return d.str()
}

// dice deals out a fuzzer's bytes as choices; past their end every choice is the first.
type dice struct{ b []byte }

func (d *dice) n(max int) int {
	if len(d.b) == 0 || max < 2 {
		return 0
	}
	x := int(d.b[0])
	d.b = d.b[1:]
	return x % max
}

func pick[T any](d *dice, of ...T) T { return of[d.n(len(of))] }

var fuzzFiles = []string{"peers.json", "dropped.json", "waits.json", "orchestrator.json", "loops.json", "auth.json", "push.json", "shares.json", "people.json", "rights.json", "harness.json", "busy.json", "agents.json", "order", "settings/testers.json", "ui.token", "keys/x", "spent.gob"}

// broken: a file of the daemon's as a hand or a crash leaves it.
func (d *dice) broken(good []byte) []byte {
	switch d.n(6) {
	case 0:
		return []byte(pick(d, "null", "{}", "[]", "[null]", `"x"`, "5", "", "{", `{"x":null}`, `{"bot":null}`, `{"":{}}`))
	case 1:
		if len(good) > 0 {
			return good[:d.n(len(good))]
		}
	case 2, 3:
		at := regexp.MustCompile(`"[^"]*"|-?\d+|true|false`).FindAllIndex(good, -1)
		if len(at) > 0 {
			i := at[d.n(len(at))]
			return slices.Concat(good[:i[0]], []byte(pick(d, "null", "{}", "[]", `"x"`, "-1", "9e99", `""`, "true")), good[i[1]:])
		}
	}
	b, _ := json.Marshal(d.value(3))
	return b
}

// FuzzRoutes: whatever a hand or a crash left in the daemon's files, and whatever a page or a session sends, no route
// panics, hangs or answers what is no JSON; a daemon that does not start on such files says why.
func FuzzRoutes(f *testing.F) {
	log.SetOutput(io.Discard)
	for i := range 6 {
		f.Add([]byte(strings.Repeat(string(rune('a'+i))+"\x01\x05\x02\x09\x03\x07\x0c\x1f\x2d\x11", 40)))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d := &dice{data}
		dir, err := os.MkdirTemp("", "vc") // a socket's path is short: t.TempDir's is not
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		t.Setenv("HOME", dir) // nothing of this machine's own is read
		t.Setenv("CLAUDE_CONFIG_DIR", dir)
		t.Setenv("CREW_OWNER", "alice")
		t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
		t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
		pub := strings.Repeat("ab", 32)
		for n, v := range map[string]string{
			"peers.json":            `{"listen":"127.0.0.1:0","allow":["` + pub + `"],"guests":[{"pub":"` + pub + `","name":"g","agent":"` + pub + `","agent_name":"ga","room":"r1"}]}`,
			"loops.json":            `[{"name":"lp","room":"r1","every":3600000,"cmd":["true"],"ran":1,"next":2}]`,
			"shares.json":           `[{"room":"r1","token":"tok","until":99999999999999,"from":1,"tree":true}]`,
			"people.json":           `{"bot":{"display":"Bo","gender":"she","role":"tester","avatar":"a","at":5,"had":"x"}}`,
			"rights.json":           `{"card":{"work":["bot"]},"lease":{"main4":["tester"]},"skill":{"x":["*"]},"at":5,"before":[{"at":1,"card":{"mr":["bot"]}}]}`,
			"agents.json":           `{"model":"opus","effort":"high","explore":"inherit","context":{"tester":150000},"models":{"tester":"opus"},"efforts":{"tester":"low"},"named":{"bot":"opus"},"namedEfforts":{"bot":"low"},"off":{"tester":["Bash","mcp__*"]}}`,
			"harness.json":          `{"name":"claude","models":["opus"],"efforts":["high"],"minWindow":1,"maxWindow":5,"tools":["Bash"],"about":{"Bash":"x"},"roles":{"tester":{"tools":["Bash"],"got":["*"]}},"at":4}`,
			"busy.json":             `{"until":{"bot":99999999999999},"ctx":{"bot":{"tokens":5,"window":9}},"paths":{"bot":"/nowhere"},"asks":{"bot":{"text":"x","at":4,"path":"/nowhere"}}}`,
			"waits.json":            `{"Queue":{"x":[{"Pub":"x","Room":"r1"}]},"Waiters":{"m":{"x":"r1"}},"Mailbox":{"bot":[{"pos":1,"id":"x","room":"r1","from":"crew","kind":"notice","ts":1,"body":{"text":"x"}}]},"Heard":{"bot":1},"HeardAt":{"bot":1},"Told":{"bot":{}}}`,
			"dropped.json":          `{"cat":true}`,
			"push.json":             `{"key":"","subs":[]}`,
			"auth.json":             `{"user":"al","hash":"pbkdf2-sha256$5$eA==$eA==","handle":"eA","sessions":[{"hash":"` + pub + `","created":4,"seen":99999999999999,"agent":"x"}],"passkeys":[{"id":"eA","key":"eA==","alg":-7,"signCount":3,"uv":true,"name":"n","created":4}]}`,
			"settings/testers.json": `{"bot":{"x":"y"}}`,
			"orchestrator.json":     `{"session":1,"comm":"x"}`,
		} {
			os.MkdirAll(filepath.Dir(filepath.Join(dir, n)), 0o700)
			if err := os.WriteFile(filepath.Join(dir, n), []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for range d.n(4) {
			p := filepath.Join(dir, pick(d, fuzzFiles...))
			good, _ := os.ReadFile(p)
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, d.broken(good), 0o600)
		}
		s, err := Start(dir)
		if err != nil {
			t.Skip(err) // it said why
		}
		defer s.Close()
		s.Store.Join("bot")
		b, _ := json.Marshal(fold.MsgBody{Text: "hi"})
		s.Store.Post(store.PostReq{As: "bot", Room: "r1", Kind: "msg", Body: b})
		h := sayPanic(s.routes())
		for range 12 {
			method, path, _ := strings.Cut(pick(d, fuzzRoutes...), " ")
			q := url.Values{}
			for range d.n(4) {
				q.Set(pick(d, "name", "room", "id", "limit", "q", "for", "after", "timeout", "root", "key", "acks", "as"), d.str())
			}
			if path == "/api/wait" {
				q.Set("timeout", "0")
			}
			body := ""
			if method == "POST" {
				v := d.value(3)
				if d.n(8) > 0 { // most often an object of the right names
					m := map[string]any{}
					for _, k := range fuzzKeys {
						if d.n(4) == 0 {
							m[k] = d.value(2)
						}
					}
					v = m
				}
				b, _ := json.Marshal(v)
				body = string(b)
			}
			r := httptest.NewRequest(method, path+"?"+q.Encode(), strings.NewReader(body))
			w := httptest.NewRecorder()
			at := time.Now()
			h.ServeHTTP(w, r)
			if w.Code == http.StatusInternalServerError && strings.Contains(w.Body.String(), "a bug in Crew") {
				t.Fatalf("%s %s?%s %s\n%s", method, path, q.Encode(), body, w.Body)
			}
			if ms := time.Since(at); ms > 3*time.Second {
				t.Fatalf("%s %s?%s %s took %s", method, path, q.Encode(), body, ms)
			}
			if strings.HasPrefix(path, "/api/") && w.Code == 200 && !json.Valid(w.Body.Bytes()) && !strings.HasPrefix(path, "/api/blob") {
				t.Fatalf("%s %s?%s %s answers no JSON: %q", method, path, q.Encode(), body, w.Body)
			}
		}
	})
}
