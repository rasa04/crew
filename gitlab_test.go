package main

import (
	"net/http"
	"net/http/httptest"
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
	got, err := gitlabLine(srv.URL + "/g/p/-/merge_requests/7/diffs")
	if err != nil {
		t.Fatal(err)
	}
	if want := "opened · pipeline failed: unit · open threads: 2 · conflicts · " + srv.URL + "/g/p/-/pipelines/99"; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got, _ := gitlabLine(srv.URL + "/g/p/-/merge_requests/8"); got != "merged into feature/x · mr8" {
		t.Fatalf("merged: %s", got)
	}
	if _, err := gitlabLine(srv.URL + "/g/p/-/issues/7"); err == nil {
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
	if got, err := gitlabLine(srv.URL + "/g/p/-/merge_requests/7"); err == nil || err.Error() != "GitLab: 302 Found" {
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
	if got, _ := gitlabLine(srv.URL + "/g/p/-/merge_requests/7"); got != "~ opened · pipeline running · mergeable · u" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("VECHE_LAST", "opened · pipeline success · u0")
	if got, _ := gitlabLine(srv.URL + "/g/p/-/merge_requests/7"); got != "~ opened · pipeline running · u" {
		t.Fatalf("got %q", got)
	}
}

// A line wakes the MR's agent only when it has something to do.
func TestGitlabNews(t *testing.T) {
	ok := &gitlabPipeline{Status: "success", WebURL: "p2"}
	for _, c := range []struct {
		why   string
		mr    gitlabMR
		p     *gitlabPipeline
		open  int
		last  string
		wakes bool
	}{
		{"a pipeline started", gitlabMR{}, &gitlabPipeline{Status: "running", WebURL: "p2"}, 0, "opened · pipeline success · p1", false},
		{"it finished", gitlabMR{}, ok, 0, "opened · pipeline running · p2", true},
		{"mergeable came", gitlabMR{}, ok, 0, "opened · pipeline success · p2", false},
		{"it failed", gitlabMR{}, &gitlabPipeline{Status: "failed", WebURL: "p2"}, 0, "opened · pipeline running · p2", true},
		{"a new thread", gitlabMR{}, ok, 2, "opened · pipeline success · open threads: 1 · p2", true},
		{"a thread resolved", gitlabMR{}, ok, 1, "opened · pipeline success · open threads: 2 · p2", false},
		{"conflicts", gitlabMR{HasConflicts: true}, ok, 0, "opened · pipeline success · p2", true},
	} {
		if got := news(c.mr, c.p, c.open, c.last); got != c.wakes {
			t.Errorf("%s: wakes = %v, want %v", c.why, got, c.wakes)
		}
	}
}
