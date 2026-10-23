package watcher

// crew jira TICKET_URL watches a Jira ticket for a loop (see watch.go): its
// status, its latest audit (a linked FIRSTAUDIT) and devtest (a linked
// DEVTEST), and the newest comment on any of them left by someone other than
// the ticket's assignee, whose account the agents write under. The audit, the
// devtest or such a comment changing wakes the ticket's agent; the ticket's
// own status moving is said without waking anyone. Inside a loop it marks the
// room's card: audit, qa, ship and prod; with no devtest, a word on the
// ticket that it ships without one ("можно без DEVTEST") makes qa a skip. The
// back and the front are audited apart, each its own FIRSTAUDIT: audit goes as
// the side furthest behind and tells both. The audit passed and the devtest
// passed or not needed, it wakes the agent to attach the ticket to its
// service's QA card (it blocks the card, the deployer's bot checks it and
// takes it into a build, or detaches it with a comment that wakes the agent
// too). Then shipped; the change settles on production for three days before
// it is accepted, and "пора принять" wakes the agent to tell its human: the
// ticket is accepted by its developer or the task's manager, never by an
// agent. A ticket done is said "Тикет закрыт".

import (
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

// jiraTime: how Jira writes a comment's or a change's time.
const jiraTime = "2006-01-02T15:04:05.000-0700"

// JiraAPI is where a site's REST API answers a token: the cloud gateway, which
// takes scoped tokens as well as classic ones.
var JiraAPI = func(cloudID string) string { return "https://api.atlassian.com/ex/jira/" + cloudID + "/rest/api/" }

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

func JiraLine(dir, loop, ticketURL string) (string, map[string]string, error) {
	ticketURL = strings.TrimSpace(ticketURL) // url.Parse fails on a space before it
	m := ticketURLRe.FindStringSubmatch(ticketURL)
	if m == nil {
		return "", nil, fmt.Errorf("not a ticket URL (https://<site>/browse/KEY-1): %s", ticketURL)
	}
	u, _ := url.Parse(ticketURL)
	auth, err := JiraAuth()
	if err != nil {
		return "", nil, err
	}
	// A site's cloud id never changes: asked once, kept.
	var tenant struct {
		CloudID string `json:"cloudId"`
	}
	cloud := hostPath(dir, "cloud", u.Host)
	if b, _ := os.ReadFile(cloud); len(b) > 0 {
		tenant.CloudID = string(b)
	} else if err := jiraGet(u.Scheme+"://"+u.Host+"/_edge/tenant_info", "", &tenant); err != nil || tenant.CloudID == "" {
		return "", nil, fmt.Errorf("no cloud id for %s: %v", u.Host, err)
	} else if os.MkdirAll(filepath.Dir(cloud), 0o700) == nil {
		os.WriteFile(cloud, []byte(tenant.CloudID), 0o600)
	}
	api := JiraAPI(tenant.CloudID)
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
			p, _, _ := strings.Cut(x.Key, "-")
			if p == "FIRSTAUDIT" {
				audits = append(audits, x)
			}
			if p != "DEVTEST" && p != "QA" {
				continue
			}
			if cur := latest[p]; cur == nil || keyNum(x.Key) > keyNum(cur.Key) {
				latest[p] = x
			}
		}
	}
	browse := u.Scheme + "://" + u.Host + "/browse/"
	ref := func(k string) string { return "[" + k + "](" + browse + k + ")" }
	status := fact{k: "status", v: issue.Fields.Status.Name, say: "Тикет: «" + issue.Fields.Status.Name + "»"}
	if issue.Fields.Status.Category.Key == "done" {
		status.say = "Тикет закрыт: «" + issue.Fields.Status.Name + "»"
	}
	facts := []fact{status}
	card := map[string]string{}
	keys := []string{issue.Key}
	sides, err := auditSides(api, auth, audits)
	if err != nil {
		return "", nil, err
	}
	var notes, states []string
	for _, s := range sides {
		x := s.x
		facts = append(facts, fact{k: strings.TrimSpace("audit " + s.name), v: x.Key + " " + x.Fields.Status.Name, wake: true,
			say: map[string]string{"": "Аудит", "бэк": "Аудит бэка", "фронт": "Аудит фронта"}[s.name] + verdict(x.Fields.Status) + " — " + ref(x.Key)})
		notes = append(notes, strings.TrimSpace(s.name+" "+x.Key+" "+x.Fields.Status.Name))
		states = append(states, jiraState(x.Fields.Status))
		keys = append(keys, x.Key)
	}
	for _, st := range []string{"fail", "run", "wait", "ok", "skip"} { // the side furthest behind
		if slices.Contains(states, st) {
			card["audit"] = st + " " + strings.Join(notes, " · ")
			break
		}
	}
	qa := fact{k: "qa"}
	if x := latest["DEVTEST"]; x != nil {
		qa = fact{k: "qa", v: x.Key + " " + x.Fields.Status.Name, say: "Девтест" + verdict(x.Fields.Status) + " — " + ref(x.Key), wake: true}
		card["qa"] = jiraState(x.Fields.Status) + " " + x.Key + " " + x.Fields.Status.Name
		keys = append(keys, x.Key)
	}
	ours := ""
	if issue.Fields.Assignee != nil {
		ours = issue.Fields.Assignee.AccountID
	}
	var said struct {
		who, key, body string
		at             time.Time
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
			at, err := time.Parse(jiraTime, x.Created)
			// ponytail: the deployer is told by its name, as in GitLab; its comments are launch logs, but for its bot's word on shipping
			deployer := strings.Contains(strings.ToLower(x.Author.DisplayName), "deploy")
			if err != nil || x.Author.AccountID == ours || deployer && !strings.Contains(x.Body, "[jira-parser]") {
				continue
			}
			if newest && at.After(said.at) {
				said.who, said.key, said.body, said.at = x.Author.DisplayName, k, x.Body, at
			}
			newest = false
			if k == issue.Key && skipBy == "" && noDevtestRe.MatchString(x.Body) {
				skipBy = x.Author.DisplayName
			}
		}
	}
	if dt := latest["DEVTEST"]; skipBy != "" && (dt == nil || jiraState(dt.Fields.Status) == "skip") {
		card["qa"] = "skip без девтестов — " + skipBy
		qa = fact{k: "qa", v: "skip " + skipBy, say: "Можно без девтеста — " + skipBy, wake: true}
	}
	facts = append(facts, qa)
	card["todo"] = "" // waiting to be taken up while the status is To Do's; taken up, the field goes
	if issue.Fields.Status.Category.Key == "new" {
		card["todo"] = "wait " + issue.Fields.Status.Name
	}
	rel := latest["QA"]
	switch st := issue.Fields.Status.Name; {
	case st == "Отгружено":
		at, err := jiraShippedAt(api, issue.Key, auth)
		if err != nil {
			return "", nil, err
		}
		card["ship"] = "ok отгружено " + at.Local().Format("02.01")
		if due := at.Add(settleFor); time.Now().Before(due) {
			card["prod"] = "run до " + due.Local().Format("02.01 15:04")
			facts = append(facts, fact{k: "prod", v: "run", say: "Отгружен " + at.Local().Format("02.01") + ", проверяем на проде до " + due.Local().Format("02.01 15:04")})
		} else {
			card["prod"] = "wait пора принять"
			facts = append(facts, fact{k: "prod", v: "wait", say: "Три дня на проде прошли: пора принять", wake: true})
		}
	case st == "Принято":
		card["ship"], card["prod"], card["accepted"] = "ok отгружено", "ok", "ok принято"
	case rel != nil:
		card["ship"] = "run в релизе " + rel.Key + " " + rel.Fields.Status.Name
		say := "В релизе " + ref(rel.Key) + ": «" + rel.Fields.Status.Name + "»"
		if rel.Fields.Status.Name == "Backlog на перенос" { // the service's card: a build takes the ticket from there
			card["ship"] = "run прикреплён к " + rel.Key
			say = "Прикреплён к отгрузке " + ref(rel.Key) + ", ждёт сборки"
		}
		facts = append(facts, fact{k: "release", v: rel.Key + " " + rel.Fields.Status.Name, say: say})
	case issue.Fields.Status.Category.Key == "done":
	case strings.HasPrefix(card["audit"], "ok") && strings.HasPrefix(card["qa"], "ok"):
		card["ship"] = "wait прикрепить к отгрузке"
		facts = append(facts, fact{k: "ready", v: "yes", say: "Аудит и девтест пройдены: пора прикреплять к отгрузке", wake: true})
	case strings.HasPrefix(card["audit"], "ok") && strings.HasPrefix(card["qa"], "skip"):
		card["ship"] = "wait прикрепить к отгрузке"
		facts = append(facts, fact{k: "ready", v: "yes", say: "Аудит пройден, девтест не нужен: пора прикреплять к отгрузке", wake: true})
	case st == "Готово к отгрузке":
		card["ship"] = "wait готово к отгрузке"
	default: // off its release, not shipped: the card must not keep saying it is, or crew prepush keeps its branches
		card["ship"], card["prod"] = "", ""
	}
	if said.who != "" {
		body := []rune(strings.Join(strings.Fields(jiraLinkRe.ReplaceAllString(jiraMentionRe.ReplaceAllString(jiraParserRe.ReplaceAllString(said.body, ""), "@"), "$1")), " "))
		if len(body) > 200 {
			body = append(body[:200], '…')
		}
		facts = append(facts, fact{k: "comment", v: said.who + " " + said.key + " " + said.at.Format(time.RFC3339), wake: true, news: true,
			say: "💬 " + said.who + " в " + ref(said.key) + ": «" + string(body) + "»"})
	}
	line, err := lookBack(dir, loop, ticketURL).tell(facts)
	return line, card, err
}

// verdict: a step's Jira status, in a word when it is settled.
func verdict(s jiraStatus) string {
	switch jiraState(s) {
	case "ok":
		return " пройден"
	case "fail":
		return " не пройден"
	}
	return ": «" + s.Name + "»"
}

// jiraMentionRe: a mention in a comment's text, an account id to people.
var jiraMentionRe = regexp.MustCompile(`\[~accountid:[^\]]*\]`)

// jiraParserRe: the head of the deployer's bot's comment on shipping.
var jiraParserRe = regexp.MustCompile(`^\*\[jira-parser\][^*]*\*`)

// jiraLinkRe: a link in a comment's text, [what|where], to what it says.
var jiraLinkRe = regexp.MustCompile(`\[([^|\]]+)\|[^\]]+\]`)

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
		if cur := newest[side]; cur == nil || keyNum(x.Key) > keyNum(cur.Key) {
			newest[side] = x
		}
	}
	names := slices.Sorted(maps.Keys(newest)) // бэк before фронт
	out := make([]auditSide, 0, len(names))
	for _, n := range names {
		x := newest[n]
		if len(names) == 1 {
			n = ""
		}
		out = append(out, auditSide{n, x})
	}
	return out, nil
}

// settleFor: how long a shipped change lives on production before it is accepted.
const settleFor = 72 * time.Hour

// jiraShippedAt: when the ticket last became shipped, from its history.
func jiraShippedAt(api, key, auth string) (time.Time, error) {
	var h struct {
		Total  int `json:"total"`
		Values []struct {
			Created string `json:"created"`
			Items   []struct {
				Field    string `json:"field"`
				ToString string `json:"toString"`
			} `json:"items"`
		} `json:"values"`
	}
	page := func(start int) error {
		return jiraGet(fmt.Sprintf("%s3/issue/%s/changelog?startAt=%d&maxResults=100", api, key, start), auth, &h)
	}
	if err := page(0); err != nil {
		return time.Time{}, err
	}
	if h.Total > len(h.Values) { // the oldest come first: the last shipping is on the last page
		if err := page(h.Total - 100); err != nil {
			return time.Time{}, err
		}
	}
	var at time.Time
	for _, v := range h.Values {
		for _, it := range v.Items {
			if t, err := time.Parse(jiraTime, v.Created); err == nil && it.Field == "status" && it.ToString == "Отгружено" && t.After(at) {
				at = t
			}
		}
	}
	if at.IsZero() {
		return at, errors.New(key + ": shipped, but its history does not say when")
	}
	return at, nil
}

// keyNum: the number of a Jira key, 7 of KEY-7.
func keyNum(key string) int { _, s, _ := strings.Cut(key, "-"); n, _ := strconv.Atoi(s); return n }

// JiraAuth: JIRA_EMAIL and JIRA_TOKEN, or the files ~/.jira-email and
// ~/.jira-token (an API token that reads Jira work: read:jira-work).
func JiraAuth() (string, error) {
	email, token := secret("JIRA_EMAIL", ".jira-email"), secret("JIRA_TOKEN", ".jira-token")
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
	_, err = fetch(req, out, func(resp *http.Response) error {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return errors.New("Jira rejected the token (401): expired, or without read:jira-work")
		case http.StatusNotFound:
			return errors.New("Jira: not found or no access (404)")
		}
		return fmt.Errorf("Jira: %s", resp.Status)
	})
	return err
}
