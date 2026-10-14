package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestJiraLine(t *testing.T) {
	t.Setenv("JIRA_EMAIL", "me@x")
	t.Setenv("JIRA_TOKEN", "tok")
	comments := map[string]string{
		"T-1": `{"comments":[{"author":{"accountId":"me","displayName":"Me"},"created":"2026-10-14T12:09:00.000+0500"},
			{"author":{"accountId":"rm","displayName":"Egor"},"created":"2026-10-13T10:51:00.000+0500","body":"Можно без DEVTEST"}]}`,
		"FIRSTAUDIT-9":   `{"comments":[{"author":{"accountId":"aud","displayName":"Auditor"},"created":"2026-10-14T11:00:00.000+0500"}]}`,
		"DEVTEST-5":      `{"comments":[{"author":{"accountId":"qa","displayName":"Olga"},"created":"2026-10-14T13:20:00.000+0500"}]}`,
		"FIRSTAUDIT-100": `{"comments":[]}`,
		"T-2":            `{"comments":[]}`,
		"T-3":            `{"comments":[]}`,
		"T-4":            `{"comments":[]}`,
		"FIRSTAUDIT-20":  `{"comments":[]}`,
		"FIRSTAUDIT-21":  `{"comments":[]}`,
	}
	labels := map[string]string{"FIRSTAUDIT-20": `["backend","core"]`, "FIRSTAUDIT-21": `["core","frontend"]`}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); r.URL.Path != "/_edge/tenant_info" && (u != "me@x" || p != "tok") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch path := r.URL.Path; {
		case path == "/_edge/tenant_info":
			w.Write([]byte(`{"cloudId":"c1"}`))
		case path == "/c1/3/issue/T-1":
			w.Write([]byte(`{"key":"T-1","fields":{"status":{"name":"Аудит кода/Тестирование","statusCategory":{"key":"indeterminate"}},
				"assignee":{"accountId":"me"},"issuelinks":[
				{"inwardIssue":{"key":"FIRSTAUDIT-9","fields":{"status":{"name":"Аудит ок","statusCategory":{"key":"done"}}}}},
				{"inwardIssue":{"key":"FIRSTAUDIT-100","fields":{"status":{"name":"Аудит не ок","statusCategory":{"key":"done"}}}}},
				{"inwardIssue":{"key":"DEVTEST-5","fields":{"status":{"name":"В процессе","statusCategory":{"key":"indeterminate"}}}}},
				{"outwardIssue":{"key":"UXCOPY-1","fields":{"status":{"name":"Done","statusCategory":{"key":"done"}}}}}]}}`))
		case path == "/c1/3/issue/T-4":
			w.Write([]byte(`{"key":"T-4","fields":{"status":{"name":"Аудит кода/Тестирование","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[
				{"inwardIssue":{"key":"FIRSTAUDIT-21","fields":{"status":{"name":"Нужен аудит","statusCategory":{"key":"new"}}}}},
				{"inwardIssue":{"key":"FIRSTAUDIT-20","fields":{"status":{"name":"Аудит ок","statusCategory":{"key":"done"}}}}}]}}`))
		case strings.HasPrefix(path, "/c1/3/issue/FIRSTAUDIT-"):
			l := labels[strings.TrimPrefix(path, "/c1/3/issue/")]
			if l == "" {
				l = "[]"
			}
			w.Write([]byte(`{"fields":{"labels":` + l + `}}`))
		case path == "/c1/3/issue/T-2" || path == "/c1/3/issue/T-3":
			w.Write([]byte(`{"key":"` + strings.TrimPrefix(path, "/c1/3/issue/") + `","fields":{"status":{"name":"Отгружено","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[]}}`))
		case strings.HasSuffix(path, "/changelog"):
			ago := map[bool]time.Duration{true: 4 * 24 * time.Hour, false: time.Hour}[strings.Contains(path, "T-2")]
			w.Write([]byte(`{"values":[{"created":"` + time.Now().Add(-ago).Format("2006-01-02T15:04:05.000-0700") + `","items":[{"field":"status","toString":"Отгружено"}]}]}`))
		case strings.HasSuffix(path, "/comment"):
			w.Write([]byte(comments[strings.TrimSuffix(strings.TrimPrefix(path, "/c1/2/issue/"), "/comment")]))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	jiraHTTP.Transport = srv.Client().Transport
	defer func() { jiraHTTP.Transport = nil }()
	api := jiraAPI
	jiraAPI = func(cloud string) string { return srv.URL + "/" + cloud + "/" }
	defer func() { jiraAPI = api }()

	t.Setenv("VECHE_LAST", "")
	line, card, err := jiraLine(srv.URL + "/browse/T-1")
	if err != nil {
		t.Fatal(err)
	}
	want := "T-1 Аудит кода/Тестирование · аудит FIRSTAUDIT-100 Аудит не ок · QA DEVTEST-5 В процессе · 💬 Olga в DEVTEST-5 "
	if !strings.HasPrefix(line, "~ "+want) { // the first look wakes nobody
		t.Errorf("line: %s", line)
	}
	if card["audit"] != "fail FIRSTAUDIT-100 Аудит не ок" || card["qa"] != "run DEVTEST-5 В процессе" {
		t.Errorf("card: %v", card)
	}
	t.Setenv("VECHE_LAST", "T-1 В работе · "+jiraNews(line))
	if line, _, _ := jiraLine(srv.URL + "/browse/T-1"); !strings.HasPrefix(line, "~ ") {
		t.Errorf("the ticket's own status woke the agent: %s", line)
	}
	t.Setenv("VECHE_LAST", "T-1 Аудит кода/Тестирование · аудит FIRSTAUDIT-9 Аудит ок")
	if line, _, _ := jiraLine(srv.URL + "/browse/T-1"); strings.HasPrefix(line, "~ ") {
		t.Errorf("a new audit and a comment woke nobody: %s", line)
	}
	if line, card, err := jiraLine(srv.URL + "/browse/T-4"); err != nil || card["audit"] != "wait бэк FIRSTAUDIT-20 Аудит ок · фронт FIRSTAUDIT-21 Нужен аудит" ||
		!strings.Contains(line, " · аудит бэк FIRSTAUDIT-20 Аудит ок · аудит фронт FIRSTAUDIT-21 Нужен аудит") {
		t.Errorf("the back audited, the front waiting: %s %v %v", line, card, err)
	}
	if _, card, err := jiraLine(srv.URL + "/browse/T-2"); err != nil || card["prod"] != "wait пора принять" || !strings.HasPrefix(card["ship"], "ok отгружено ") {
		t.Errorf("three days after shipping: %v %v", card, err)
	}
	if _, card, _ := jiraLine(srv.URL + "/browse/T-3"); !strings.HasPrefix(card["prod"], "run до ") {
		t.Errorf("an hour after shipping: %v", card)
	}
	if !noDevtestRe.MatchString("Тесты будут проводиться тестировщиками после релиза раздела") || noDevtestRe.MatchString("тесты прошли") {
		t.Error("the words for shipping without a devtest")
	}
	if _, _, err := jiraLine(srv.URL + "/browse/T-1/x"); err == nil {
		t.Error("a URL that is no ticket passed")
	}
}
