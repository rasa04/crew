package watcher

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/loop"
)

func TestJiraLine(t *testing.T) {
	t.Setenv("JIRA_EMAIL", "me@x")
	t.Setenv("JIRA_TOKEN", "tok")
	comments := map[string]string{
		"T-1": `{"comments":[{"author":{"accountId":"me","displayName":"Me"},"created":"2026-10-14T12:09:00.000+0500"},
			{"author":{"accountId":"rm","displayName":"Egor"},"created":"2026-10-13T10:51:00.000+0500","body":"Можно без DEVTEST"}]}`,
		"FIRSTAUDIT-9": `{"comments":[{"author":{"accountId":"aud","displayName":"Auditor"},"created":"2026-10-14T11:00:00.000+0500"}]}`,
		"DEVTEST-5": `{"comments":[{"author":{"accountId":"qa","displayName":"Olga"},"created":"2026-10-14T13:20:00.000+0500","body":"Нашла баг, [~accountid:712020:abc]  смотри\nшаг 3 в [STARS-59|https://x/59]"},
			{"author":{"accountId":"dp","displayName":"Deployer 3000"},"created":"2026-10-14T14:00:00.000+0500","body":"Запуск из STARS"}]}`,
	}
	labels := map[string]string{"FIRSTAUDIT-20": `["backend","core"]`, "FIRSTAUDIT-21": `["core","frontend"]`}
	t1, devtest := "Аудит кода/Тестирование", "В процессе"
	t6, t6qa := "Аудит кода/Тестирование", ""
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); r.URL.Path != "/_edge/tenant_info" && (u != "me@x" || p != "tok") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch path := r.URL.Path; {
		case path == "/_edge/tenant_info":
			w.Write([]byte(`{"cloudId":"c1"}`))
		case path == "/c1/3/issue/T-1":
			w.Write([]byte(`{"key":"T-1","fields":{"status":{"name":"` + t1 + `","statusCategory":{"key":"indeterminate"}},
				"assignee":{"accountId":"me"},"issuelinks":[
				{"inwardIssue":{"key":"FIRSTAUDIT-9","fields":{"status":{"name":"Аудит ок","statusCategory":{"key":"done"}}}}},
				{"inwardIssue":{"key":"FIRSTAUDIT-100","fields":{"status":{"name":"Аудит не ок","statusCategory":{"key":"done"}}}}},
				{"inwardIssue":{"key":"DEVTEST-5","fields":{"status":{"name":"` + devtest + `","statusCategory":{"key":"indeterminate"}}}}},
				{"outwardIssue":{"key":"UXCOPY-1","fields":{"status":{"name":"Done","statusCategory":{"key":"done"}}}}}]}}`))
		case path == "/c1/3/issue/T-4":
			w.Write([]byte(`{"key":"T-4","fields":{"status":{"name":"Аудит кода/Тестирование","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[
				{"inwardIssue":{"key":"FIRSTAUDIT-21","fields":{"status":{"name":"Нужен аудит","statusCategory":{"key":"new"}}}}},
				{"inwardIssue":{"key":"FIRSTAUDIT-20","fields":{"status":{"name":"Аудит ок","statusCategory":{"key":"done"}}}}}]}}`))
		case path == "/c1/3/issue/T-6":
			w.Write([]byte(`{"key":"T-6","fields":{"status":{"name":"` + t6 + `","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[` + t6qa + `
				{"inwardIssue":{"key":"FIRSTAUDIT-30","fields":{"status":{"name":"Аудит ок","statusCategory":{"key":"done"}}}}},
				{"inwardIssue":{"key":"DEVTEST-6","fields":{"status":{"name":"Тест ОК","statusCategory":{"key":"done"}}}}}]}}`))
		case path == "/c1/3/issue/T-8": // taken off its release: the devtest found a bug
			w.Write([]byte(`{"key":"T-8","fields":{"status":{"name":"В работе","statusCategory":{"key":"indeterminate"}},"assignee":{"accountId":"me"},"issuelinks":[
				{"inwardIssue":{"key":"FIRSTAUDIT-31","fields":{"status":{"name":"Аудит ок","statusCategory":{"key":"done"}}}}},
				{"inwardIssue":{"key":"DEVTEST-8","fields":{"status":{"name":"ТЕСТ НЕ ОК","statusCategory":{"key":"done"}}}}}]}}`))
		case path == "/c1/3/issue/T-5":
			w.Write([]byte(`{"key":"T-5","fields":{"status":{"name":"Принято","statusCategory":{"key":"done"}},"assignee":{"accountId":"me"},"issuelinks":[]}}`))
		case path == "/c1/3/issue/T-7":
			w.Write([]byte(`{"key":"T-7","fields":{"status":{"name":"К выполнению","statusCategory":{"key":"new"}},"assignee":{"accountId":"me"},"issuelinks":[]}}`))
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
			if at := r.URL.Query().Get("startAt"); (at == "" || at == "0") && strings.Contains(path, "T-2") { // a long history: the shipping is on its last page
				w.Write([]byte(`{"total":150,"values":[{"created":"2026-01-02T10:00:00.000+0500","items":[{"field":"status","toString":"В работе"}]}]}`))
				return
			}
			w.Write([]byte(`{"values":[{"created":"` + time.Now().Add(-ago).Format("2006-01-02T15:04:05.000-0700") + `","items":[{"field":"status","toString":"Отгружено"}]}]}`))
		case strings.HasSuffix(path, "/comment"):
			c := comments[strings.TrimSuffix(strings.TrimPrefix(path, "/c1/2/issue/"), "/comment")]
			if c == "" {
				c = `{"comments":[]}`
			}
			w.Write([]byte(c))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	watchHTTP.Transport = srv.Client().Transport
	defer func() { watchHTTP.Transport = nil }()
	api := JiraAPI
	JiraAPI = func(cloud string) string { return srv.URL + "/" + cloud + "/" }
	defer func() { JiraAPI = api }()
	ref := func(k string) string { return "[" + k + "](" + srv.URL + "/browse/" + k + ")" }
	dir := t.TempDir()

	line, card, err := JiraLine(dir, "", srv.URL+"/browse/T-1")
	if err != nil {
		t.Fatal(err)
	}
	want := "~ Тикет: «Аудит кода/Тестирование»\nАудит не пройден — " + ref("FIRSTAUDIT-100") + "\nДевтест: «В процессе» — " + ref("DEVTEST-5") +
		"\n💬 Olga в " + ref("DEVTEST-5") + ": «Нашла баг, @ смотри шаг 3 в STARS-59»"
	if line != want { // outside a loop: all there is, waking nobody
		t.Errorf("line:\n%s\nwant\n%s", line, want)
	}
	if card["audit"] != "fail FIRSTAUDIT-100 Аудит не ок" || card["qa"] != "run DEVTEST-5 В процессе" {
		t.Errorf("card: %v", card)
	}

	for _, c := range []struct{ why, t1, devtest, want string }{
		{"the first look", t1, devtest, want},
		{"nothing new", t1, devtest, ""},
		{"only the ticket moved", "Готово к отгрузке", devtest, "~ Тикет: «Готово к отгрузке»"},
		{"the devtest passed", "Готово к отгрузке", "Тест ОК", "Девтест пройден — " + ref("DEVTEST-5")},
	} {
		t1, devtest = c.t1, c.devtest
		if line, _, err := JiraLine(dir, "jira-t-1", srv.URL+"/browse/T-1"); err != nil || line != c.want {
			t.Errorf("%s: %q %v, want %q", c.why, line, err, c.want)
		}
	}

	// The audit and the devtest passed: time to attach it to the service's QA card.
	qaCard := func(k, st string) string {
		return `{"outwardIssue":{"key":"` + k + `","fields":{"status":{"name":"` + st + `","statusCategory":{"key":"new"}}}}},`
	}
	ready := "Аудит и девтест пройдены: пора прикреплять к отгрузке"
	for _, c := range []struct{ why, t6, qa, comment, want, ship string }{
		{"ready", t6, "", "", "~ Тикет: «Аудит кода/Тестирование»\nАудит пройден — " + ref("FIRSTAUDIT-30") + "\nДевтест пройден — " + ref("DEVTEST-6") + "\n" + ready, "wait прикрепить к отгрузке"},
		{"attached", "Готово к отгрузке", qaCard("QA-20919", "Backlog на перенос"), "", "~ Тикет: «Готово к отгрузке»\nПрикреплён к отгрузке " + ref("QA-20919") + ", ждёт сборки", "run прикреплён к QA-20919"},
		{"the bot detached it", "Готово к отгрузке", "", "*[jira-parser] Готовность к отгрузке*\\n\\nТикет не поедет в отгрузку, пока не исправлено:\\n\\n* Нет аудита в [https://g/mr/1|https://g/mr/1].",
			ready + "\n💬 Deployer 3000 в " + ref("T-6") + ": «Тикет не поедет в отгрузку, пока не исправлено: * Нет аудита в https://g/mr/1.»", "wait прикрепить к отгрузке"},
		{"in a build", "Готово к отгрузке", qaCard("QA-26095", "master"), "", "~ В релизе " + ref("QA-26095") + ": «master»", "run в релизе QA-26095 master"},
	} {
		t6, t6qa = c.t6, c.qa
		if c.comment != "" {
			comments["T-6"] = `{"comments":[{"author":{"accountId":"dp","displayName":"Deployer 3000"},"created":"2026-10-14T18:21:00.000+0300","body":"` + c.comment + `"}]}`
		}
		if line, card, err := JiraLine(dir, "jira-t-6", srv.URL+"/browse/T-6"); err != nil || line != c.want || card["ship"] != c.ship {
			t.Errorf("%s: %q %q %v, want %q %q", c.why, line, card["ship"], err, c.want, c.ship)
		}
	}
	// Where things stand, for the page: states, not the comment.
	if b, _ := os.ReadFile(loop.NowPath(dir, "jira-t-6")); string(b) != "Тикет: «Готово к отгрузке»\nАудит пройден — "+ref("FIRSTAUDIT-30")+"\nДевтест пройден — "+ref("DEVTEST-6")+"\nВ релизе "+ref("QA-26095")+": «master»" {
		t.Errorf("now: %q", b)
	}
	// The same loop name on another ticket: a first look, not a diff against the other's facts.
	if line, _, err := JiraLine(dir, "jira-t-6", srv.URL+"/browse/T-4"); err != nil || !strings.HasPrefix(line, "~ Тикет: «Аудит кода/Тестирование»") {
		t.Errorf("another ticket under the loop's name: %q %v", line, err)
	}

	if line, card, err := JiraLine(dir, "", srv.URL+"/browse/T-4"); err != nil || card["audit"] != "wait бэк FIRSTAUDIT-20 Аудит ок · фронт FIRSTAUDIT-21 Нужен аудит" ||
		!strings.Contains(line, "\nАудит бэка пройден — "+ref("FIRSTAUDIT-20")+"\nАудит фронта: «Нужен аудит» — "+ref("FIRSTAUDIT-21")) {
		t.Errorf("the back audited, the front waiting: %s %v %v", line, card, err)
	}
	if line, card, err := JiraLine(dir, "", srv.URL+"/browse/T-2"); err != nil || card["prod"] != "wait пора принять" || !strings.HasPrefix(card["ship"], "ok отгружено ") ||
		!strings.HasSuffix(line, "\nТри дня на проде прошли: пора принять") {
		t.Errorf("three days after shipping: %s %v %v", line, card, err)
	}
	if _, card, _ := JiraLine(dir, "", srv.URL+"/browse/T-3"); !strings.HasPrefix(card["prod"], "run до ") {
		t.Errorf("an hour after shipping: %v", card)
	}
	if line, card, _ := JiraLine(dir, "", " "+srv.URL+"/browse/T-5\n"); line != "~ Тикет закрыт: «Принято»" || card["accepted"] != "ok принято" { // a loop's --until '^Тикет закрыт' ends there
		t.Errorf("done: %q", line)
	}
	if !noDevtestRe.MatchString("Тесты будут проводиться тестировщиками после релиза раздела") || noDevtestRe.MatchString("тесты прошли") {
		t.Error("the words for shipping without a devtest")
	}
	if _, card, err := JiraLine(dir, "", srv.URL+"/browse/T-7"); err != nil || card["todo"] != "wait К выполнению" {
		t.Fatalf("a ticket to do: %v %q", err, card["todo"])
	}
	if _, card, _ := JiraLine(dir, "", srv.URL+"/browse/T-4"); card["todo"] != "" {
		t.Fatalf("a ticket taken up keeps todo %q", card["todo"])
	}
	// Its card said «in a release» and crew prepush keeps its branches as they are: the card must hear it is out.
	_, card, err = JiraLine(dir, "", srv.URL+"/browse/T-8")
	if ship, set := card["ship"]; err != nil || !set || ship != "" {
		t.Fatalf("a ticket off its release leaves the card's ship as it was: %v %v", card, err)
	}
	if prod, set := card["prod"]; !set || prod != "" {
		t.Fatalf("a ticket off its release leaves the card's prod as it was: %v", card)
	}
	if _, _, err := JiraLine(dir, "", srv.URL+"/browse/T-1/x"); err == nil {
		t.Error("a URL that is no ticket passed")
	}
}
