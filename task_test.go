package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTaskLoopAsksEachAtItsPace(t *testing.T) {
	t.Setenv("JIRA_EMAIL", "me@x")
	t.Setenv("JIRA_TOKEN", "tok")
	t.Setenv("GITLAB_TOKEN", "tok")
	t.Setenv("VECHE_ROOM", "")
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.EscapedPath()]++
		mu.Unlock()
		switch r.URL.EscapedPath() {
		case "/_edge/tenant_info":
			w.Write([]byte(`{"cloudId":"c1"}`))
		case "/c1/3/issue/T-9":
			w.Write([]byte(`{"key":"T-9","fields":{"status":{"name":"В работе","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[]}}`))
		case "/c1/2/issue/T-9/comment":
			w.Write([]byte(`{"comments":[]}`))
		case "/api/v4/projects/g%2Fp/merge_requests/7":
			w.Write([]byte(`{"state":"opened","target_branch":"master","detailed_merge_status":"mergeable"}`))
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
	t.Setenv("VECHE_LOOP", "task-t-9")
	mrs := []string{srv.URL + "/g/p/-/merge_requests/7", srv.URL + "/g/p/-/merge_requests/8", "https://127.0.0.1:1/g/p/-/merge_requests/5"}

	line, card, err := taskLine(dir, srv.URL+"/browse/T-9", mrs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "~ Тикет: «В работе»\n") || !strings.Contains(line, "\n!8 · Влит в master") || card["todo"] != "" {
		t.Fatalf("the first look: %q %v", line, card)
	}
	if !downNow(dir, "127.0.0.1:1") { // the MR behind the VPN is silent, and so for a minute for every loop
		t.Fatal("an unreachable host not marked")
	}
	if b, _ := os.ReadFile(nowPath(dir, "task-t-9")); !strings.Contains(string(b), "Тикет: «В работе»") || !strings.Contains(string(b), "!8 · Влит в master") {
		t.Fatalf("now: %q", b)
	}
	if os.Getenv("VECHE_LOOP") != "task-t-9" {
		t.Fatal("the loop's name not given back")
	}

	if line, _, _ := taskLine(dir, srv.URL+"/browse/T-9", mrs); line != "" || hit("/c1/3/issue/T-9") != 1 ||
		hit("/api/v4/projects/g%2Fp/merge_requests/7") != 2 || hit("/api/v4/projects/g%2Fp/merge_requests/8") != 1 {
		t.Fatalf("the next run asks the MR only, the merged one not at all: %q %v", line, hits)
	}
	t.Setenv("VECHE_ASKED", "1")
	if taskLine(dir, srv.URL+"/browse/T-9", mrs); hit("/c1/3/issue/T-9") != 2 {
		t.Fatal("asked, the loop does not look at the ticket")
	}

	ran := time.Now().UnixMilli()
	lp := Loop{Name: "task-t-9", Cmd: []string{"/bin/veche", "task", srv.URL + "/browse/T-9", mrs[0]}, Every: 3 * time.Minute, Ran: ran}
	got := lp.checks(dir, "[!8]("+mrs[1]+") влит")
	if len(got) != 2 || got[1] != (loopCheck{mrs[0], ran + 180000}) || got[0].URL != srv.URL+"/browse/T-9" || got[0].Next != ran+720000 {
		t.Fatalf("the ticket at the first run ten minutes on, the open MR at the next run, the merged one not at all: %+v", got)
	}
}

func TestTaskMRsFromArgsDeduped(t *testing.T) {
	t.Setenv("VECHE_ROOM", "")
	got := taskMRs(t.TempDir(), []string{"https://g/x/-/merge_requests/1/diffs", "https://g/x/-/merge_requests/1", "[!2](https://g/y/-/merge_requests/2) влит"})
	if strings.Join(got, " ") != "https://g/x/-/merge_requests/1 https://g/y/-/merge_requests/2" {
		t.Fatalf("%q", got)
	}
}
