package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/loop"
)

func TestTaskLoopAsksEachAtItsPace(t *testing.T) {
	t.Setenv("JIRA_EMAIL", "me@x")
	t.Setenv("JIRA_TOKEN", "tok")
	t.Setenv("GITLAB_TOKEN", "tok")
	t.Setenv("CREW_ROOM", "")
	var mu sync.Mutex
	hits := map[string]int{}
	jiraDown, mr7 := false, `{"state":"opened","target_branch":"master","detailed_merge_status":"mergeable"}`
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.EscapedPath()]++
		mu.Unlock()
		switch r.URL.EscapedPath() {
		case "/_edge/tenant_info":
			w.Write([]byte(`{"cloudId":"c1"}`))
		case "/c1/3/issue/T-9":
			if jiraDown {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Write([]byte(`{"key":"T-9","fields":{"status":{"name":"В работе","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[]}}`))
		case "/c1/2/issue/T-9/comment":
			w.Write([]byte(`{"comments":[]}`))
		case "/api/v4/projects/g%2Fp/merge_requests/7":
			w.Write([]byte(mr7))
		case "/api/v4/projects/g%2Fp/merge_requests/7/discussions":
			w.Write([]byte(`[]`))
		case "/api/v4/projects/g%2Fp/merge_requests/8":
			w.Write([]byte(`{"state":"merged","target_branch":"master"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	api := jiraAPI
	jiraAPI = func(cloud string) string { return srv.URL + "/" + cloud + "/" }
	defer func() { jiraAPI = api }()
	hit := func(p string) int { mu.Lock(); defer mu.Unlock(); return hits[p] }
	dir := t.TempDir()
	mrs := []string{srv.URL + "/g/p/-/merge_requests/7", srv.URL + "/g/p/-/merge_requests/8", "https://127.0.0.1:1/g/p/-/merge_requests/5"}

	line, card, err := taskLine(dir, "task-t-9", srv.URL+"/browse/T-9", mrs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "~ Тикет: «В работе»\n") || !strings.Contains(line, "\n!8 · Влит в master") || card["todo"] != "" {
		t.Fatalf("the first look: %q %v", line, card)
	}
	if !downNow(dir, "127.0.0.1:1") { // the MR behind the VPN is silent, and so for a minute for every loop
		t.Fatal("an unreachable host not marked")
	}
	if b, _ := os.ReadFile(loop.NowPath(dir, "task-t-9")); !strings.Contains(string(b), "Тикет: «В работе»") || !strings.Contains(string(b), "!8 · Влит в master") {
		t.Fatalf("now: %q", b)
	}

	if line, _, _ := taskLine(dir, "task-t-9", srv.URL+"/browse/T-9", mrs, nil); line != "" || hit("/c1/3/issue/T-9") != 1 ||
		hit("/api/v4/projects/g%2Fp/merge_requests/7") != 2 || hit("/api/v4/projects/g%2Fp/merge_requests/8") != 1 {
		t.Fatalf("the next run asks the MR only, the merged one not at all: %q %v", line, hits)
	}
	t.Setenv("CREW_ASKED", "1")
	if taskLine(dir, "task-t-9", srv.URL+"/browse/T-9", mrs, nil); hit("/c1/3/issue/T-9") != 2 {
		t.Fatal("asked, the loop does not look at the ticket")
	}

	ran := time.Now().UnixMilli()
	lp := loop.Loop{Name: "task-t-9", Cmd: []string{"/bin/crew", "task", srv.URL + "/browse/T-9", mrs[0]}, Every: 3 * time.Minute, Ran: ran}
	got := checks(dir, lp, "[!8]("+mrs[1]+") влит")
	if len(got) != 2 || got[1] != (loopCheck{mrs[0], ran + 180000}) || got[0].URL != srv.URL+"/browse/T-9" || got[0].Next != ran+720000 {
		t.Fatalf("the ticket at the first run ten minutes on, the open MR at the next run, the merged one not at all: %+v", got)
	}

	mu.Lock()
	jiraDown, mr7 = true, `{"state":"merged","target_branch":"master"}`
	mu.Unlock()
	if line, _, err := taskLine(dir, "task-t-9", srv.URL+"/browse/T-9", mrs, nil); err != nil || line != "!7 · Влит в master" {
		t.Fatalf("Jira down, the MRs still speak: %q %v", line, err)
	}
}

func TestMRsOfOneNumberKeepTheirOwnState(t *testing.T) {
	a, b := "https://g/back/core/-/merge_requests/12", "https://g/front/v3/-/merge_requests/12"
	pa, xa := mrPart(a, []string{a, b})
	pb, _ := mrPart(b, []string{a, b})
	if pa == pb || pa != "mr-back_core-12" || xa != "back/core!12 · " {
		t.Fatalf("%q %q %q", pa, pb, xa)
	}
	if p, x := mrPart(a, []string{a}); p != "mr-12" || x != "!12 · " { // alone: the name its loop kept before
		t.Fatalf("%q %q", p, x)
	}
}

func TestTaskMRsFromArgsDeduped(t *testing.T) {
	t.Setenv("CREW_ROOM", "")
	got, _ := taskMRs(t.TempDir(), []string{"https://g/x/-/merge_requests/1/diffs", "https://g/x/-/merge_requests/1", "[!2](https://g/y/-/merge_requests/2) влит"})
	if strings.Join(got, " ") != "https://g/x/-/merge_requests/1 https://g/y/-/merge_requests/2" {
		t.Fatalf("%q", got)
	}
}

// An MR GitLab will not show (a token gone stale, no access) is the loop's
// error like the ticket's, not a line on stderr nobody reads.
func TestTaskLoopSaysAnMRItCannotRead(t *testing.T) {
	t.Setenv("JIRA_EMAIL", "me@x")
	t.Setenv("JIRA_TOKEN", "tok")
	t.Setenv("GITLAB_TOKEN", "tok")
	t.Setenv("CREW_ROOM", "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/_edge/tenant_info":
			w.Write([]byte(`{"cloudId":"c1"}`))
		case "/c1/3/issue/T-9":
			w.Write([]byte(`{"key":"T-9","fields":{"status":{"name":"В работе","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[]}}`))
		case "/c1/2/issue/T-9/comment":
			w.Write([]byte(`{"comments":[]}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	api := jiraAPI
	jiraAPI = func(cloud string) string { return srv.URL + "/" + cloud + "/" }
	defer func() { jiraAPI = api }()
	dir, mr := t.TempDir(), srv.URL+"/g/p/-/merge_requests/7"

	if line, _, err := taskLine(dir, "task-t-9", srv.URL+"/browse/T-9", []string{mr}, nil); err != nil || line != "~ Тикет: «В работе»" {
		t.Fatalf("the ticket speaks, the MR's error goes with it: %q %v", line, err)
	}
	if line, _, err := taskLine(dir, "task-t-9", srv.URL+"/browse/T-9", []string{mr}, nil); err == nil || err.Error() != "!7 · GitLab rejected the token (401)" || line != "" {
		t.Fatalf("nothing else to say, the MR's error is the run's: %q %v", line, err)
	}
	t.Setenv("CREW_ASKED", "1") // the ticket looked at again, with nothing to say: its marks for the card still go
	if line, card, err := taskLine(dir, "task-t-9", srv.URL+"/browse/T-9", []string{mr}, nil); err == nil || line != "" || card == nil {
		t.Fatalf("the ticket's marks went with the MR's error: %q %v %v", line, card, err)
	}
}
