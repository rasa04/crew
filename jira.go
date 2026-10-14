package main

// veche jira TICKET_URL prints one line about a Jira ticket, made for a loop:
// its status, its latest audit (a linked FIRSTAUDIT) and devtest (a linked
// DEVTEST), and the newest comment on any of them left by someone other than
// the ticket's assignee, whose account the agents write under. The audit, the
// devtest or such a comment changing wakes the ticket's agent; the ticket's
// own status moving is said without waking anyone. Inside a loop it marks the
// room's card: audit and qa; with no devtest, a word on the ticket that it
// ships without one ("можно без DEVTEST") makes qa a skip. The back and the
// front are audited apart, each its own FIRSTAUDIT: audit goes as the side
// furthest behind and tells both. Shipping is the
// ticket's own status: ready, in a release (a QA card linked), shipped; then
// the change settles on production for three days before it is accepted, and
// "пора принять" wakes the agent to accept it. A ticket done starts its line
// with "done".

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var jiraHTTP = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// jiraAPI is where a site's REST API answers a token: the cloud gateway, which
// takes scoped tokens as well as classic ones.
var jiraAPI = func(cloudID string) string { return "https://api.atlassian.com/ex/jira/" + cloudID + "/rest/api/" }

// noDevtestRe: a ticket shipping without a devtest, as release managers put it.
var noDevtestRe = regexp.MustCompile(`(?i)без\s*(dev\s*-?test|девтест|дев\s*-?тест)|тест\S*\s[^.]*после\s+релиза`)

var ticketURLRe = regexp.MustCompile(`^https?://[^/]+/browse/([A-Z][A-Z0-9]*-\d+)$`)

type jiraStatus struct {
	Name     string `json:"name"`
	Category struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

type jiraLinked struct {
	Key    string `json:"key"`
	Fields struct {
		Status jiraStatus `json:"status"`
	} `json:"fields"`
}

// jiraStates: how a step's status reads on the track; what is not named goes by its category.
var jiraStates = map[string]string{
	"Нужен аудит": "wait", "Кросс-аудит ок": "run", "Аудит ок": "ok", "Аудит не ок": "fail", "Тестирование не ок": "fail",
	"Не готово к тестам": "wait", "Готово к тестированию": "wait", "Тест на паузе": "wait", "В процессе": "run",
	"Баг": "fail", "ТЕСТ НЕ ОК": "fail", "Нужны правки": "fail", "Тест ОК": "ok", "Готов": "ok", "Неактуально": "skip",
}

func jiraState(s jiraStatus) string {
	if v, ok := jiraStates[s.Name]; ok {
		return v
	}
	return map[string]string{"new": "wait", "indeterminate": "run", "done": "ok"}[s.Category.Key]
}

func jiraLine(ticketURL string) (string, map[string]string, error) {
	m := ticketURLRe.FindStringSubmatch(strings.TrimSpace(ticketURL))
	if m == nil {
		return "", nil, fmt.Errorf("not a ticket URL (https://<site>/browse/KEY-1): %s", ticketURL)
	}
	u, _ := url.Parse(ticketURL)
	auth, err := jiraAuth()
	if err != nil {
		return "", nil, err
	}
	var tenant struct {
		CloudID string `json:"cloudId"`
	}
	if err := jiraGet(u.Scheme+"://"+u.Host+"/_edge/tenant_info", "", &tenant); err != nil || tenant.CloudID == "" {
		return "", nil, fmt.Errorf("no cloud id for %s: %v", u.Host, err)
	}
	api := jiraAPI(tenant.CloudID)
	var issue struct {
		Key    string `json:"key"`
		Fields struct {
			Status   jiraStatus `json:"status"`
			Assignee *struct {
				AccountID string `json:"accountId"`
			} `json:"assignee"`
			Links []struct {
				In  *jiraLinked `json:"inwardIssue"`
				Out *jiraLinked `json:"outwardIssue"`
			} `json:"issuelinks"`
		} `json:"fields"`
	}
	if err := jiraGet(api+"3/issue/"+m[1]+"?fields=status,assignee,issuelinks", auth, &issue); err != nil {
		return "", nil, err
	}
	// The newest of each: a second devtest or release replaces the first.
	latest := map[string]*jiraLinked{}
	var audits []*jiraLinked
	for _, l := range issue.Fields.Links {
		for _, x := range []*jiraLinked{l.In, l.Out} {
			if x == nil {
				continue
			}
			p, n, _ := strings.Cut(x.Key, "-")
			if p == "FIRSTAUDIT" {
				audits = append(audits, x)
			}
			if p != "DEVTEST" && p != "QA" {
				continue
			}
			if cur := latest[p]; cur == nil || keyNum(n) > keyNum(strings.TrimPrefix(cur.Key, p+"-")) {
				latest[p] = x
			}
		}
	}
	parts := []string{issue.Key + " " + issue.Fields.Status.Name}
	if issue.Fields.Status.Category.Key == "done" {
		parts[0] = "done · " + parts[0]
	}
	card := map[string]string{}
	keys := []string{issue.Key}
	sides, err := auditSides(api, auth, audits)
	if err != nil {
		return "", nil, err
	}
	var notes, states []string
	for _, s := range sides {
		n := strings.TrimSpace(s.name + " " + s.x.Key + " " + s.x.Fields.Status.Name)
		parts = append(parts, "аудит "+n)
		notes, states = append(notes, n), append(states, jiraState(s.x.Fields.Status))
		keys = append(keys, s.x.Key)
	}
	for _, st := range []string{"fail", "run", "wait", "ok", "skip"} { // the side furthest behind
		if slices.Contains(states, st) {
			card["audit"] = st + " " + strings.Join(notes, " · ")
			break
		}
	}
	if x := latest["DEVTEST"]; x != nil {
		parts = append(parts, "QA "+x.Key+" "+x.Fields.Status.Name)
		card["qa"] = jiraState(x.Fields.Status) + " " + x.Key + " " + x.Fields.Status.Name
		keys = append(keys, x.Key)
	}
	switch st := issue.Fields.Status.Name; st {
	case "Готово к отгрузке":
		card["ship"] = "wait готово к отгрузке"
		if rel := latest["QA"]; rel != nil {
			card["ship"] = "run в релизе " + rel.Key + " " + rel.Fields.Status.Name
		}
		parts = append(parts, "отгрузка: "+strings.TrimPrefix(strings.TrimPrefix(card["ship"], "wait "), "run "))
	case "Отгружено":
		at, err := jiraShippedAt(api, issue.Key, auth)
		if err != nil {
			return "", nil, err
		}
		card["ship"] = "ok отгружено " + at.Local().Format("02.01")
		if due := at.Add(settleFor); time.Now().Before(due) {
			card["prod"] = "run до " + due.Local().Format("02.01 15:04")
			parts = append(parts, "отгружено "+at.Local().Format("02.01")+", приживается до "+due.Local().Format("02.01 15:04"))
		} else {
			card["prod"] = "wait пора принять"
			parts = append(parts, "отгружено "+at.Local().Format("02.01")+", три дня прошли: пора принять")
		}
	case "Принято":
		card["ship"], card["prod"] = "ok отгружено", "ok принято"
	}
	ours := ""
	if issue.Fields.Assignee != nil {
		ours = issue.Fields.Assignee.AccountID
	}
	var said struct {
		who, key string
		at       time.Time
	}
	skipBy := "" // who said it ships without a devtest
	for _, k := range keys {
		var c struct {
			Comments []struct {
				Author struct {
					AccountID   string `json:"accountId"`
					DisplayName string `json:"displayName"`
				} `json:"author"`
				Created string `json:"created"`
				Body    string `json:"body"` // plain text in API 2
			} `json:"comments"`
		}
		if err := jiraGet(api+"2/issue/"+k+"/comment?orderBy=-created&maxResults=20", auth, &c); err != nil {
			return "", nil, err
		}
		newest := true
		for _, x := range c.Comments {
			at, err := time.Parse("2006-01-02T15:04:05.000-0700", x.Created)
			if err != nil || x.Author.AccountID == ours {
				continue
			}
			if newest && at.After(said.at) {
				said.who, said.key, said.at = x.Author.DisplayName, k, at
			}
			newest = false
			if k == issue.Key && skipBy == "" && noDevtestRe.MatchString(x.Body) {
				skipBy = x.Author.DisplayName
			}
		}
	}
	if dt := latest["DEVTEST"]; skipBy != "" && (dt == nil || jiraState(dt.Fields.Status) == "skip") {
		card["qa"] = "skip без девтестов — " + skipBy
		if dt == nil {
			parts = append(parts, "QA без девтестов — "+skipBy)
		}
	}
	if said.who != "" {
		parts = append(parts, fmt.Sprintf("💬 %s в %s %s", said.who, said.key, said.at.Local().Format("02.01 15:04")))
	}
	line := strings.Join(parts, " · ")
	if last := os.Getenv("VECHE_LAST"); last == "" || jiraNews(last) == jiraNews(line) {
		line = "~ " + line // the first look, or only the ticket's own status moved
	}
	return line, card, nil
}

type auditSide struct {
	name string // бэк or фронт; none while there is one side
	x    *jiraLinked
}

// auditSides: the newest audit of each side, by its label backend or
// frontend. One audit needs no look at its labels.
func auditSides(api, auth string, audits []*jiraLinked) ([]auditSide, error) {
	newest := map[string]*jiraLinked{}
	for _, x := range audits {
		side := ""
		if len(audits) > 1 {
			var l struct {
				Fields struct {
					Labels []string `json:"labels"`
				} `json:"fields"`
			}
			if err := jiraGet(api+"3/issue/"+x.Key+"?fields=labels", auth, &l); err != nil {
				return nil, err
			}
			for _, lb := range l.Fields.Labels {
				if n := map[string]string{"backend": "бэк", "frontend": "фронт"}[lb]; n != "" {
					side = n
				}
			}
		}
		if cur := newest[side]; cur == nil || keyNum(strings.TrimPrefix(x.Key, "FIRSTAUDIT-")) > keyNum(strings.TrimPrefix(cur.Key, "FIRSTAUDIT-")) {
			newest[side] = x
		}
	}
	names := slices.Sorted(maps.Keys(newest)) // бэк before фронт
	out := make([]auditSide, 0, len(names))
	for _, n := range names {
		if len(names) == 1 {
			out = append(out, auditSide{"", newest[n]})
		} else {
			out = append(out, auditSide{n, newest[n]})
		}
	}
	return out, nil
}

// settleFor: how long a shipped change lives on production before it is accepted.
const settleFor = 72 * time.Hour

// jiraShippedAt: when the ticket last became shipped, from its history.
func jiraShippedAt(api, key, auth string) (time.Time, error) {
	var h struct {
		Values []struct {
			Created string `json:"created"`
			Items   []struct {
				Field    string `json:"field"`
				ToString string `json:"toString"`
			} `json:"items"`
		} `json:"values"`
	}
	if err := jiraGet(api+"3/issue/"+key+"/changelog?maxResults=100", auth, &h); err != nil {
		return time.Time{}, err
	}
	var at time.Time
	for _, v := range h.Values {
		for _, it := range v.Items {
			if t, err := time.Parse("2006-01-02T15:04:05.000-0700", v.Created); err == nil && it.Field == "status" && it.ToString == "Отгружено" && t.After(at) {
				at = t
			}
		}
	}
	if at.IsZero() {
		return at, errors.New(key + ": shipped, but its history does not say when")
	}
	return at, nil
}

// jiraNews: what of a line wakes the agent — all but the ticket's own status.
func jiraNews(line string) string {
	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(line, "~ "), "done · "), " · ")
	return strings.Join(parts[1:], " · ")
}

func keyNum(s string) int { n, _ := strconv.Atoi(s); return n }

// jiraAuth: JIRA_EMAIL and JIRA_TOKEN, or the files ~/.jira-email and
// ~/.jira-token (an API token that reads Jira work: read:jira-work).
func jiraAuth() (string, error) {
	h, _ := os.UserHomeDir()
	read := func(env, file string) string {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v
		}
		b, _ := os.ReadFile(filepath.Join(h, file))
		return strings.TrimSpace(string(b))
	}
	email, token := read("JIRA_EMAIL", ".jira-email"), read("JIRA_TOKEN", ".jira-token")
	if email == "" || token == "" {
		return "", errors.New("no Jira token: put the account's email in ~/.jira-email and an API token (read:jira-work) in ~/.jira-token")
	}
	return email + ":" + token, nil
}

func jiraGet(u, auth string, out any) error {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if auth != "" {
		e, t, _ := strings.Cut(auth, ":")
		req.SetBasicAuth(e, t)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := jiraHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("no connection to %s", req.URL.Host) // one line, the same every time: loops dedupe it
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return errors.New("Jira rejected the token (401): expired, or without read:jira-work")
	case resp.StatusCode == http.StatusNotFound:
		return errors.New("Jira: not found or no access (404)")
	case resp.StatusCode >= 300:
		return fmt.Errorf("Jira: %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
