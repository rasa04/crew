package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitlabLine(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		const mr = "/api/v4/projects/g%2Fp/merge_requests/7"
		switch r.URL.EscapedPath() {
		case mr:
			w.Write([]byte(`{"state":"opened","target_branch":"master","has_conflicts":true,"draft":false,"detailed_merge_status":"conflict",
				"head_pipeline":{"id":99,"project_id":3,"status":"failed","web_url":"` + srv.URL + `/g/p/-/pipelines/99"}}`))
		case "/api/v4/projects/g%2Fp/merge_requests/8":
			w.Write([]byte(`{"state":"merged","target_branch":"feature/x"}`))
		case "/api/v4/projects/3/pipelines/99/jobs":
			w.Write([]byte(`[{"name":"unit","allow_failure":false},{"name":"lint","allow_failure":true}]`))
		case mr + "/discussions":
			if r.URL.Query().Get("page") == "1" {
				w.Header().Set("X-Next-Page", "2")
				w.Write([]byte(`[{"notes":[{"resolvable":true,"resolved":false}]},{"notes":[{"resolvable":false}]}]`))
			} else {
				w.Write([]byte(`[{"notes":[{"resolvable":true,"resolved":true}]},{"notes":[{"resolvable":true,"resolved":false}]}]`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	got, err := gitlabLine(t.TempDir(), "", srv.URL+"/g/p/-/merge_requests/7/diffs", true)
	if err != nil {
		t.Fatal(err)
	}
	if want := "~ Пайплайн [#99](" + srv.URL + "/g/p/-/pipelines/99) упал: unit\nОткрытых тредов: 2\nКонфликт с master"; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got, _ := gitlabLine(t.TempDir(), "", srv.URL+"/g/p/-/merge_requests/8", true); got != "~ Влит в feature/x" {
		t.Fatalf("merged: %s", got)
	}
	if _, err := gitlabLine(t.TempDir(), "", srv.URL+"/g/p/-/issues/7", true); err == nil {
		t.Fatal("an issue URL passed for a merge request")
	}
	if _, err := gitlabLine(t.TempDir(), "", strings.Replace(srv.URL, "://", "://git.example@", 1)+"/g/p/-/merge_requests/7", true); err == nil {
		t.Fatal("a URL that names one host and asks another passed")
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"state":"merged","target_branch":"` + r.Header.Get("PRIVATE-TOKEN") + `"}`))
	}))
	defer plain.Close()
	if got, _ := gitlabLine(t.TempDir(), "", plain.URL+"/g/p/-/merge_requests/8", true); got != "~ Влит в " {
		t.Fatalf("the token went in the clear: %q", got)
	}
}

func TestGitlabTokenStaysWithTheURLsHost(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"state":"merged","target_branch":"got ` + r.Header.Get("PRIVATE-TOKEN") + `"}`))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL+"/moved", http.StatusFound))
	defer srv.Close()
	if got, err := gitlabLine(t.TempDir(), "", srv.URL+"/g/p/-/merge_requests/7", true); err == nil || err.Error() != "GitLab: 302 Found" {
		t.Fatalf("a redirect was followed: %q %v", got, err)
	}
}

// In a loop it says what changed, and wakes the agent only for what is its to do.
func TestGitlabTellsWhatChanged(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	mr, threads := "", "[]"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/discussions") {
			w.Write([]byte(threads))
		} else {
			w.Write([]byte(`{"state":"opened","target_branch":"master","author":{"username":"me"},` + mr + `}`))
		}
	}))
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	dir := t.TempDir()
	pipe := func(id int, st string) string {
		return fmt.Sprintf(`"head_pipeline":{"id":%d,"project_id":3,"status":"%s","web_url":"p%d"}`, id, st, id)
	}
	for _, c := range []struct{ why, mr, threads, want string }{
		{"the first look", pipe(5, "running") + `,"detailed_merge_status":"mergeable"`, "[]", "~ Можно вливать"},
		{"nothing new", pipe(5, "pending") + `,"detailed_merge_status":"mergeable"`, "[]", ""},
		{"the pipeline passed", pipe(5, "success") + `,"detailed_merge_status":"mergeable"`, "[]", "Пайплайн [#5](p5) прошёл"},
		{"a push: GitLab rechecks", pipe(6, "running") + `,"detailed_merge_status":"checking"`, "[]", ""},
		{"a new thread", pipe(6, "running") + `,"detailed_merge_status":"mergeable"`, `[{"notes":[{"resolvable":true,"resolved":false,"author":{"username":"rev"}}]}]`, "Новый тред, открытых: 1"},
		{"it resolved", pipe(6, "running") + `,"detailed_merge_status":"mergeable"`, "[]", "~ Все треды закрыты"},
		{"conflicts", pipe(6, "running") + `,"has_conflicts":true`, "[]", "Конфликт с master"},
		{"in a release: conflicts are not the agent's", pipe(6, "running") + `,"has_conflicts":true`, `[{"notes":[{"body":".","resolvable":true,"resolved":false,"author":{"username":"deployer"}}]}]`, "~ 🔒 В отгрузке (точка деплоера): ветку не трогать"},
	} {
		mr, threads = c.mr, c.threads
		if got, err := gitlabLine(dir, "mr-7", srv.URL+"/g/p/-/merge_requests/7", true); err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", c.why, got, err, c.want)
		}
	}
}

func TestGitlabFrozen(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const mr = "/api/v4/projects/g%2Fp/merge_requests/7"
		switch r.URL.EscapedPath() {
		case mr:
			w.Write([]byte(`{"iid":7,"state":"opened","target_branch":"master","has_conflicts":true,"author":{"username":"me"}}`))
		case "/api/v4/projects/g%2Fp/merge_requests":
			if r.URL.Query().Get("source_branch") == "broken" {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			if r.URL.Query().Get("source_branch") != "feature/X-1" {
				w.Write([]byte(`[]`))
				return
			}
			w.Write([]byte(`[{"iid":7,"author":{"username":"me"}}]`))
		case mr + "/discussions":
			w.Write([]byte(`[
				{"notes":[{"body":"Замечание 1","resolvable":true,"resolved":false,"created_at":"2026-10-13T12:40:00Z","author":{"username":"kabramov"}}]},
				{"notes":[{"body":"аудит ок","created_at":"2026-10-13T13:00:00Z","author":{"username":"me"}}]},
				{"notes":[{"body":"Аудит ок, спасибо","created_at":"2026-10-13T14:01:00Z","author":{"username":"kabramov"}}]},
				{"notes":[{"body":".","resolvable":true,"resolved":false,"author":{"username":"deployer"}}]}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	line, err := gitlabLine(t.TempDir(), "", srv.URL+"/g/p/-/merge_requests/7", true)
	if err != nil {
		t.Fatal(err)
	}
	if line != "~ Открытых тредов: 1\n🔒 В отгрузке (точка деплоера): ветку не трогать\nКонфликт с master" { // the deployer's mark is not a thread
		t.Errorf("line: %s", line)
	}
	host := strings.TrimPrefix(srv.URL, "https://")
	branches, _ := pushedBranches(strings.NewReader("refs/heads/a 1111 refs/heads/feature/X-1 0000\nrefs/heads/b 2222 refs/heads/free 0000\n(delete) 0000 refs/heads/gone 3333\n"))
	why, err := prepush("https://"+host+"/g/p.git", branches)
	if err != nil || why != "feature/X-1: в отгрузке (точка деплоера в !7)" {
		t.Errorf("prepush: %q %v", why, err)
	}
	// A branch GitLab fails to answer for does not let through one found frozen.
	if why, err := prepush("https://"+host+"/g/p.git", []string{"feature/X-1", "broken"}); err == nil || why != "feature/X-1: в отгрузке (точка деплоера в !7)" {
		t.Errorf("prepush past a failed lookup: %q %v", why, err)
	}
}

// An ok is for the code it saw: a reviewer's thread opened after it unfreezes the MR.
func TestAuditOkReopened(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	threads := `[{"notes":[{"body":"аудит ок","created_at":"2026-10-13T13:57:00Z","author":{"username":"kabramov"}}]},
		{"notes":[{"body":"P2","resolvable":true,"resolved":false,"created_at":"2026-10-14T10:20:00Z","author":{"username":"kkurentsov"}}]}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(threads)) }))
	defer srv.Close()
	n, err := mrNotes(srv.URL+"/mr", "tok", "me")
	if err != nil || n.auditOK != "" || n.open != 1 {
		t.Fatalf("%+v %v", n, err)
	}
	threads = `[{"notes":[{"body":"Q","resolvable":true,"resolved":false,"created_at":"2026-10-13T12:40:00Z","author":{"username":"kabramov"}}]},
		{"notes":[{"body":"аудит ок","created_at":"2026-10-13T14:01:00Z","author":{"username":"kabramov"}}]}]`
	if n, _ := mrNotes(srv.URL+"/mr", "tok", "me"); n.auditOK != "kabramov" {
		t.Fatalf("an ok after the threads did not hold: %+v", n)
	}
}

func TestRemoteProject(t *testing.T) {
	for in, want := range map[string]string{
		"git@git.example.com:acme/backend.git":            "git.example.com core/backend",
		"ssh://git@git.example.com:2222/acme/backend.git": "git.example.com core/backend",
		"https://git.example.com/acme/backend":            "git.example.com core/backend",
		"/some/local/path":                                   " ",
	} {
		h, p, _ := remoteProject(in)
		if got := h + " " + p; got != want && !(want == " " && h == "") {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestOwnBranchIsTheCardsBranchAlone(t *testing.T) {
	for field, want := range map[string]bool{
		"feature/SETTINGS-274 @ ea14afb2dca (без кеша)":           true,
		"feature/SETTINGS-274":                                    true,
		"стек: feature/SETTINGS-273 → master; SETTINGS-274 → 273": false,
		"SETTINGS-274-m4 @ b6ec5936ff3":                           false,
		"":                                                        false,
	} {
		if got := ownBranch(field, "feature/SETTINGS-274"); got != want {
			t.Errorf("%q: %v", field, got)
		}
	}
}

// The token goes where it belongs: to its own host when one is set, else
// only to a host a person named, never to one an agent put in a card.
func TestGitlabTokenGoesOnlyWhereItBelongs(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	t.Setenv("GITLAB_HOST", "")
	if tokenFor("git.example", true) != "tok" || tokenFor("evil.example", false) != "" {
		t.Fatal("no host set: a typed URL gets it, a card's does not")
	}
	t.Setenv("GITLAB_HOST", "git.example")
	if tokenFor("git.example", false) != "tok" || tokenFor("evil.example", true) != "" {
		t.Fatal("a host set: it alone gets the token, whoever named it")
	}
	// A card's MR GitLab hides from no token says where the token goes, not that there is none.
	t.Setenv("GITLAB_HOST", "")
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	if _, err := gitlabLine(t.TempDir(), "", srv.URL+"/g/p/-/merge_requests/7", false); err == nil || !strings.Contains(err.Error(), "GITLAB_HOST") {
		t.Fatalf("the token held back: %v", err)
	}
}

// Without a token, threads closed to anonymous reads go unsaid; a blip of
// GitLab's is an error, not threads closed that open again and wake the agent.
func TestGitlabTokenlessBlipIsNoNews(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "")
	t.Setenv("GITLAB_HOST", "")
	t.Setenv("HOME", t.TempDir())
	answer := http.StatusOK
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/discussions") {
			w.Write([]byte(`{"state":"opened","target_branch":"master","author":{"username":"me"}}`))
		} else if answer != http.StatusOK {
			w.WriteHeader(answer)
		} else {
			w.Write([]byte(`[{"notes":[{"body":"fix","resolvable":true,"author":{"username":"rev"}}]},{"notes":[{"body":"and this","resolvable":true,"author":{"username":"rev"}}]}]`))
		}
	}))
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	u := srv.URL + "/g/p/-/merge_requests/7"

	answer = http.StatusUnauthorized
	if got, err := gitlabLine(t.TempDir(), "mr-7", u, false); err != nil || got != "" {
		t.Fatalf("threads closed to anonymous reads: %q %v", got, err)
	}
	dir := t.TempDir()
	answer = http.StatusOK
	if got, err := gitlabLine(dir, "mr-7", u, false); err != nil || got != "~ Открытых тредов: 2" {
		t.Fatalf("the first look: %q %v", got, err)
	}
	answer = http.StatusBadGateway
	if got, err := gitlabLine(dir, "mr-7", u, false); err == nil {
		t.Fatalf("a 502 read as threads: %q", got)
	}
	answer = http.StatusOK
	if got, err := gitlabLine(dir, "mr-7", u, false); err != nil || got != "" {
		t.Fatalf("after the blip: %q %v", got, err)
	}
}
