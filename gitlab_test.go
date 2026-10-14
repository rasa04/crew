package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitlabLine(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		const mr = "/api/v4/projects/g%2Fp/merge_requests/7"
		switch r.URL.EscapedPath() {
		case mr:
			w.Write([]byte(`{"state":"opened","has_conflicts":true,"draft":false,"detailed_merge_status":"conflict",
				"head_pipeline":{"id":99,"project_id":3,"status":"failed","web_url":"` + srv.URL + `/g/p/-/pipelines/99"}}`))
		case "/api/v4/projects/g%2Fp/merge_requests/8":
			w.Write([]byte(`{"state":"merged","target_branch":"feature/x","web_url":"mr8"}`))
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
	got, _, err := gitlabLine(srv.URL + "/g/p/-/merge_requests/7/diffs")
	if err != nil {
		t.Fatal(err)
	}
	if want := "opened · pipeline failed: unit · open threads: 2 · conflicts · " + srv.URL + "/g/p/-/pipelines/99"; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got, card, _ := gitlabLine(srv.URL + "/g/p/-/merge_requests/8"); got != "merged into feature/x · mr8" || card["ship"] != "ok влит в feature/x" {
		t.Fatalf("merged: %s", got)
	}
	if _, _, err := gitlabLine(srv.URL + "/g/p/-/issues/7"); err == nil {
		t.Fatal("an issue URL passed for a merge request")
	}
}

func TestGitlabTokenStaysWithTheURLsHost(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"state":"merged","web_url":"got ` + r.Header.Get("PRIVATE-TOKEN") + `"}`))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL+"/moved", http.StatusFound))
	defer srv.Close()
	if got, _, err := gitlabLine(srv.URL + "/g/p/-/merge_requests/7"); err == nil || err.Error() != "GitLab: 302 Found" {
		t.Fatalf("a redirect was followed: %q %v", got, err)
	}
}

func TestGitlabKeepsMergeableWhileGitlabRechecks(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/g%2Fp/merge_requests/7":
			w.Write([]byte(`{"state":"opened","detailed_merge_status":"checking","head_pipeline":{"id":5,"project_id":3,"status":"running","web_url":"u"}}`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	t.Setenv("VECHE_LAST", "opened · pipeline success · mergeable · u0")
	if got, _, _ := gitlabLine(srv.URL + "/g/p/-/merge_requests/7"); got != "~ opened · pipeline running · mergeable · u" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("VECHE_LAST", "opened · pipeline success · u0")
	if got, _, _ := gitlabLine(srv.URL + "/g/p/-/merge_requests/7"); got != "~ opened · pipeline running · u" {
		t.Fatalf("got %q", got)
	}
}

// A line wakes the MR's agent only when it has something to do.
func TestGitlabNews(t *testing.T) {
	ok := &gitlabPipeline{Status: "success", WebURL: "p2"}
	for _, c := range []struct {
		why    string
		mr     gitlabMR
		p      *gitlabPipeline
		open   int
		frozen bool
		last   string
		wakes  bool
	}{
		{"a pipeline started", gitlabMR{}, &gitlabPipeline{Status: "running", WebURL: "p2"}, 0, false, "opened · pipeline success · p1", false},
		{"it finished", gitlabMR{}, ok, 0, false, "opened · pipeline running · p2", true},
		{"mergeable came", gitlabMR{}, ok, 0, false, "opened · pipeline success · p2", false},
		{"it failed", gitlabMR{}, &gitlabPipeline{Status: "failed", WebURL: "p2"}, 0, false, "opened · pipeline running · p2", true},
		{"a new thread", gitlabMR{}, ok, 2, false, "opened · pipeline success · open threads: 1 · p2", true},
		{"a thread resolved", gitlabMR{}, ok, 1, false, "opened · pipeline success · open threads: 2 · p2", false},
		{"conflicts", gitlabMR{HasConflicts: true}, ok, 0, false, "opened · pipeline success · p2", true},
		{"conflicts in a frozen MR", gitlabMR{HasConflicts: true}, ok, 0, true, "opened · pipeline success · p2", false},
	} {
		if got := news(c.mr, c.p, c.open, c.frozen, c.last); got != c.wakes {
			t.Errorf("%s: wakes = %v, want %v", c.why, got, c.wakes)
		}
	}
}

func TestGitlabFrozen(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "tok")
	t.Setenv("VECHE_LAST", "")
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const mr = "/api/v4/projects/g%2Fp/merge_requests/7"
		switch r.URL.EscapedPath() {
		case mr:
			w.Write([]byte(`{"iid":7,"state":"opened","has_conflicts":true,"author":{"username":"me"}}`))
		case "/api/v4/projects/g%2Fp/merge_requests":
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
	gitlabHTTP.Transport = srv.Client().Transport
	defer func() { gitlabHTTP.Transport = nil }()
	line, card, err := gitlabLine(srv.URL + "/g/p/-/merge_requests/7")
	if err != nil {
		t.Fatal(err)
	}
	if line != "opened · no pipeline · open threads: 1 · 🔒 в отгрузке · conflicts" { // the reviewer's thread is news; the deployer's mark is not a thread
		t.Errorf("line: %s", line)
	}
	if card["audit"] != "" || card["ship"] != "run точка деплоера" {
		t.Errorf("card: %v", card)
	}
	host := strings.TrimPrefix(srv.URL, "https://")
	why, err := prepush("https://"+host+"/g/p.git", strings.NewReader("refs/heads/a 1111 refs/heads/feature/X-1 0000\nrefs/heads/b 2222 refs/heads/free 0000\n(delete) 0000 refs/heads/gone 3333\n"))
	if err != nil || why != "feature/X-1: в отгрузке (точка деплоера в !7)" {
		t.Errorf("prepush: %q %v", why, err)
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
