package main

// veche task: one loop for a task — its ticket and its merge requests, each at
// its own pace. The MRs are asked at every run (the loop's --every, 3m); the
// ticket once ten minutes have passed, or at once when someone asked the loop.
// A merged or closed MR is no longer asked. Each keeps its own state beside the
// loop's (<loop>.jira.json, <loop>.mr-31754.json), and the loop's .now is
// theirs together. The ticket comes first: its «Тикет закрыт» ends the loop.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// jiraEvery: how often the ticket is asked; people move it, not pipelines.
var jiraEvery = 10 * time.Minute

var mrURLRe = regexp.MustCompile(`https?://[^\s)\]]+?/-/merge_requests/\d+`)

func taskLine(dir, ticketURL string, mrs []string) (string, map[string]string, error) {
	loop := os.Getenv("VECHE_LOOP")
	defer os.Setenv("VECHE_LOOP", loop)
	as := func(part string) string { // the state a part keeps: its own file beside the loop's
		if loop == "" {
			return ""
		}
		os.Setenv("VECHE_LOOP", loop+"."+part)
		return loop + "." + part
	}
	var lines, nows []string
	wake := false
	add := func(out, prefix string) {
		if out == "" {
			return
		}
		wake = wake || !strings.HasPrefix(out, "~ ")
		for _, l := range strings.Split(strings.TrimPrefix(out, "~ "), "\n") {
			lines = append(lines, prefix+l)
		}
	}
	now := func(name, prefix string) {
		if b, _ := os.ReadFile(nowPath(dir, name)); len(b) > 0 {
			for _, l := range strings.Split(string(b), "\n") {
				nows = append(nows, prefix+l)
			}
		}
	}
	var card map[string]string
	name := as("jira")
	if name == "" || os.Getenv("VECHE_ASKED") != "" || stale(dir, name, jiraEvery) {
		out, c, err := jiraLine(dir, ticketURL)
		if err != nil {
			return "", nil, err // the ticket is the loop's own: its error is the loop's
		}
		add(out, "")
		card = c
	}
	now(name, "")
	for _, u := range mrs {
		iid := u[strings.LastIndex(u, "/")+1:]
		name, prefix := as("mr-"+iid), "!"+iid+" · "
		if name == "" || !closedMR(dir, name) {
			if host := hostOf(u); downNow(dir, host) {
				// another loop found it unreachable a moment ago: not asked again yet
			} else if out, err := gitlabLine(dir, u); err != nil {
				if m := offlineRe.FindStringSubmatch(err.Error()); m != nil { // the VPN is off: the ticket still speaks
					markDown(dir, m[1])
				} else {
					fmt.Fprintln(os.Stderr, "veche:", prefix+err.Error())
				}
			} else {
				os.Remove(downPath(dir, host))
				add(out, prefix)
			}
		}
		now(name, prefix)
	}
	if loop != "" {
		os.WriteFile(nowPath(dir, loop), []byte(strings.Join(nows, "\n")), 0o600)
	}
	out := strings.Join(lines, "\n")
	if out != "" && !wake {
		out = "~ " + out
	}
	return out, card, nil
}

// taskMRs: the merge requests a task's loop watches — those it was started
// with and those its room's card names; a new MR in the card is watched from
// the next run.
func taskMRs(dir string, args []string) []string {
	texts := slices.Clone(args)
	if room := os.Getenv("VECHE_ROOM"); room != "" {
		if c, err := dial(dir); err == nil {
			if st, err := c.room(room, 1); err == nil {
				texts = append(texts, st.Card["mr"])
			}
		}
	}
	return mrURLs(texts)
}

// mrURLs: the merge requests the texts name, each once.
func mrURLs(texts []string) []string {
	var urls []string
	for _, s := range texts {
		for _, u := range mrURLRe.FindAllString(s, -1) {
			if !slices.Contains(urls, u) {
				urls = append(urls, u)
			}
		}
	}
	return urls
}

// loopCheck: one thing a loop asks, and when it asks it next (unix ms).
type loopCheck struct {
	URL  string `json:"url"`
	Next int64  `json:"next"`
}

// checks: what a loop asks and when. A task's loop asks its ticket once ten
// minutes have passed and each MR not yet merged or closed at every run
// (cardMR: what its room's card names); any other loop its command.
func (lp Loop) checks(dir, cardMR string) []loopCheck {
	pace := lp.pace().Milliseconds()
	next := max(lp.Ran+pace, time.Now().UnixMilli()) // overdue: it is running
	if len(lp.Cmd) < 3 || filepath.Base(lp.Cmd[0]) != "veche" || lp.Cmd[1] != "task" {
		return []loopCheck{{strings.Join(lp.Cmd, " "), next}}
	}
	jira := next
	if fi, err := os.Stat(filepath.Join(dir, "watch", lp.Name+".jira.json")); err == nil {
		for due := fi.ModTime().Add(jiraEvery).UnixMilli(); jira < due; jira += pace { // the first run once it is stale
		}
	}
	out := []loopCheck{{lp.Cmd[2], jira}}
	for _, u := range mrURLs(append(slices.Clone(lp.Cmd[3:]), cardMR)) {
		if !closedMR(dir, lp.Name+".mr-"+u[strings.LastIndex(u, "/")+1:]) {
			out = append(out, loopCheck{u, next})
		}
	}
	return out
}

// stale: whether a part's state is older than d, or there is none yet.
func stale(dir, name string, d time.Duration) bool {
	fi, err := os.Stat(filepath.Join(dir, "watch", name+".json"))
	return err != nil || time.Since(fi.ModTime()) >= d
}

// closedMR: whether the MR was seen merged or closed: nothing more to ask it.
func closedMR(dir, name string) bool {
	var prev map[string]string
	b, _ := os.ReadFile(filepath.Join(dir, "watch", name+".json"))
	json.Unmarshal(b, &prev)
	return prev["state"] == "merged" || prev["state"] == "closed"
}

// A host one loop found unreachable is not asked by any loop for a minute:
// while the VPN is off, one dial a minute asks for all of them.
func downPath(dir, host string) string {
	return filepath.Join(dir, "watch", "down", "_"+strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(host)) // a file name, whatever the host says
}

func markDown(dir, host string) {
	os.MkdirAll(filepath.Dir(downPath(dir, host)), 0o700)
	os.WriteFile(downPath(dir, host), nil, 0o600)
}

func downNow(dir, host string) bool {
	fi, err := os.Stat(downPath(dir, host))
	return err == nil && time.Since(fi.ModTime()) < time.Minute
}

func hostOf(u string) string {
	h, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://"), "/")
	return h
}
