package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store/storetest"
)

// The page, which a phone signs in to, does nothing that is a terminal's: it runs no command, lets no device in, stops
// nothing and speaks for no agent. What is the human's alone no local tool does, for an agent may be running it.
func TestWhatIsThePagesAndWhatATerminals(t *testing.T) {
	d, c := startTest(t)
	storetest.MustPost(t, d.Store, "", "r", "msg", fold.MsgBody{Text: "hi"})
	d.Store.Join("bot")
	h := d.routes()
	ask := func(page bool, method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if page {
			r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, ""))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	before := files(t, c.Dir)
	mark := filepath.Join(t.TempDir(), "ran")
	for path, body := range map[string]string{
		"stop": "", "peer/invite": "", "peer/join": `{"code":"crew-device-x"}`,
		"loop":      `{"name":"lp","room":"r","cmd":["touch","` + mark + `"],"every":1000000000}`,
		"loop/cmd":  `{"name":"lp","cmd":["touch","` + mark + `"]}`,
		"loop/stop": `{"name":"lp"}`,
		"harness":   `{"home":"x"}`,
		"asking":    `{"name":"bot","on":true}`,
		"busy":      `{"name":"bot","on":true}`,
		"join":      `{"name":"intruder"}`,
		"unlisten":  `{"names":["bot"]}`,
		"name":      `{}`,
		"heard":     `{"bot":1000}`,
	} {
		if code, say := ask(true, "POST", "/api/"+path, body); code != http.StatusForbidden {
			t.Errorf("the page called %s: %d %s", path, code, say)
		}
	}
	select {
	case <-d.done:
		t.Fatal("the page stopped the daemon")
	default:
	}
	if after := files(t, c.Dir); !slices.Equal(after, before) || len(d.loops.List()) != 0 || d.Store.Known("intruder") || d.Store.Left("bot") {
		t.Errorf("the page left %v, had %v", after, before)
	}
	if _, say := ask(true, "GET", "/api/peers", ""); strings.Contains(say, d.Store.OwnerKey()) || strings.Contains(say, "config") {
		t.Errorf("the page was shown the keys: %s", say)
	}
	if _, say := ask(false, "GET", "/api/peers", ""); !strings.Contains(say, d.Store.OwnerKey()) {
		t.Errorf("a terminal was not: %s", say)
	}
	if code, say := ask(true, "POST", "/api/post", `{"as":"bot","room":"r","kind":"msg","body":{"text":"x"}}`); code != 200 || !strings.Contains(say, `"from":"alice"`) {
		t.Errorf("the page wrote as an agent: %d %s", code, say)
	}

	storetest.MustPost(t, d.Store, "bot", "r", "msg", fold.MsgBody{Text: "at work"})
	for _, x := range []struct{ path, body string }{
		{"invite/join", `{"code":"crew-x","agent":"bot"}`},
		{"push", `{"endpoint":"https://push.example/1"}`},
		{"rights", `{"roles":{}}`},
		{"people", `{"name":"alice","display":"Bot"}`},
		{"people", `{"name":"bot","role":"builder"}`},
		{"drop", `{"name":"bot","session":999999}`},
	} {
		if code, say := ask(false, "POST", "/api/"+x.path, x.body); code != http.StatusForbidden {
			t.Errorf("a local tool called %s %s: %d %s", x.path, x.body, code, say)
		}
	}
	if d.Store.Removed("bot") || fold.LoadPeople(c.Dir)["bot"].Role != "" {
		t.Error("and was obeyed")
	}
	for _, x := range []struct {
		page bool
		body string
		role string
	}{{true, `{"name":"bot","role":"builder"}`, "builder"}, {false, `{"name":"bot","role":"tester","human":"alice"}`, "tester"}} {
		if code, say := ask(x.page, "POST", "/api/people", x.body); code != 200 || fold.LoadPeople(c.Dir)["bot"].Role != x.role {
			t.Errorf("the human set a role: %d %s", code, say)
		}
	}
	if code, say := ask(true, "POST", "/api/drop", `{"name":"bot","session":999999}`); code != 200 || !d.Store.Removed("bot") {
		t.Errorf("the human removed an agent: %d %s", code, say)
	}
}

// files: what a folder holds, by name.
func files(t *testing.T, dir string) (names []string) {
	d, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range d {
		names = append(names, e.Name())
	}
	return names
}
