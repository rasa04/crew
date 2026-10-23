package main

// crew task: one loop for a task — its ticket and its merge requests, each at
// its own pace. The MRs are asked at every run (the loop's --every, 3m); the
// ticket once ten minutes have passed, or at once when someone asked the loop.
// A merged or closed MR is no longer asked. Each keeps its own state beside the
// loop's (<loop>.jira.json, <loop>.mr-31754.json), and the loop's .now is
// theirs together. The ticket comes first: its «Тикет закрыт» ends the loop.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/platform"
)

// jiraEvery: how often the ticket is asked; people move it, not pipelines.
var jiraEvery = 10 * time.Minute

var mrURLRe = regexp.MustCompile(`https?://[^\s)\]]+?/-/merge_requests/\d+`)

// typed: the MRs a person named in the loop's command; card: those its room's card names.
func taskLine(dir, loopName, ticketURL string, typed, card []string) (string, map[string]string, error) {
	mrs := append(slices.Clone(typed), card...)
	as := func(part string) string { // the state a part keeps: its own file beside the loop's
		if loopName == "" {
			return ""
		}
		return loopName + "." + part
	}
	var lines, nows []string
	wake := false
	add := func(out, prefix string) {
		if out == "" {
			return
		}
		wake = wake || !strings.HasPrefix(out, "~ ")
		for l := range strings.SplitSeq(strings.TrimPrefix(out, "~ "), "\n") {
			lines = append(lines, prefix+l)
		}
	}
	now := func(name, prefix string) {
		if b, _ := os.ReadFile(loop.NowPath(dir, name)); len(b) > 0 {
			for l := range strings.SplitSeq(string(b), "\n") {
				nows = append(nows, prefix+l)
			}
		}
	}
	var marks map[string]string
	var failed error // the ticket's, or else the first MR's: the loop's own once nothing else is said
	name := as("jira")
	if name == "" || platform.Getenv("ASKED") != "" || stale(dir, name, jiraEvery) {
		out, c, err := jiraLine(dir, name, ticketURL)
		failed = err
		add(out, "")
		marks = c
	}
	now(name, "")
	for _, u := range mrs {
		part, prefix := mrPart(u, mrs)
		name := as(part)
		if name == "" || !closedMR(dir, name) {
			if host := hostOf(u); downNow(dir, host) {
				// another loop found it unreachable a moment ago: not asked again yet
			} else if out, err := gitlabLine(dir, name, u, slices.Contains(typed, u)); err != nil {
				if m := loop.OfflineRe.FindStringSubmatch(err.Error()); m != nil { // the VPN is off: the ticket still speaks
					markDown(dir, m[1])
				} else {
					failed = cmp.Or(failed, error(fmt.Errorf("%s%w", prefix, err)))
				}
			} else {
				os.Remove(downPath(dir, host))
				add(out, prefix)
			}
		}
		now(name, prefix)
	}
	if loopName != "" {
		os.WriteFile(loop.NowPath(dir, loopName), []byte(strings.Join(nows, "\n")), 0o600)
	}
	out := strings.Join(lines, "\n")
	if failed != nil { // an error is the loop's, once the rest has had its say; the ticket's marks go all the same
		if out == "" {
			return "", marks, failed
		}
		fmt.Fprintln(os.Stderr, "crew:", failed)
	}
	if out != "" && !wake {
		out = "~ " + out
	}
	return out, marks, nil
}

// mrPart: the name of an MR's state beside its task's loop, and its prefix in
// the loop's lines: by its number, and its project too when another MR of the
// task has the same number.
func mrPart(u string, all []string) (part, prefix string) {
	iid := u[strings.LastIndex(u, "/")+1:]
	for _, o := range all {
		if o != u && o[strings.LastIndex(o, "/")+1:] == iid {
			p, _ := url.Parse(u) // mrURLRe's: it parses
			project, _, _ := strings.Cut(strings.Trim(p.Path, "/"), "/-/")
			return "mr-" + strings.ReplaceAll(project, "/", "_") + "-" + iid, project + "!" + iid + " · "
		}
	}
	return "mr-" + iid, "!" + iid + " · "
}

// taskMRs: the merge requests a task's loop watches — those it was started
// with, and those its room's card names but the command does not; a new MR
// in the card is watched from the next run.
func taskMRs(dir string, args []string) (typed, card []string) {
	typed = mrURLs(args)
	if room := platform.Getenv("ROOM"); room != "" {
		if c, err := dial(dir); err == nil {
			if st, err := c.room(room, 1); err == nil {
				for _, u := range mrURLs([]string{st.Card["mr"]}) {
					if !slices.Contains(typed, u) {
						card = append(card, u)
					}
				}
			}
		}
	}
	return typed, card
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
func checks(dir string, lp loop.Loop, cardMR string) []loopCheck {
	pace := lp.Pace().Milliseconds()
	next := max(lp.Ran+pace, time.Now().UnixMilli()) // overdue: it is running
	if len(lp.Cmd) < 3 || !slices.Contains([]string{"crew", "veche"}, strings.TrimSuffix(filepath.Base(lp.Cmd[0]), ".exe")) || lp.Cmd[1] != "task" {
		return []loopCheck{{strings.Join(lp.Cmd, " "), next}}
	}
	jira := next
	if fi, err := os.Stat(filepath.Join(dir, "watch", lp.Name+".jira.json")); err == nil && pace > 0 {
		if due := fi.ModTime().Add(jiraEvery).UnixMilli(); jira < due { // the first run once it is stale
			jira += (due - jira + pace - 1) / pace * pace
		}
	}
	out := []loopCheck{{lp.Cmd[2], jira}}
	mrs := mrURLs(append(slices.Clone(lp.Cmd[3:]), cardMR))
	for _, u := range mrs {
		if part, _ := mrPart(u, mrs); !closedMR(dir, lp.Name+"."+part) {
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
func downPath(dir, host string) string { return hostPath(dir, "down", host) }

// hostPath: a file of what loops keep about a host, under watch/kind.
func hostPath(dir, kind, host string) string {
	return filepath.Join(dir, "watch", kind, "_"+strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(host)) // a file name, whatever the host says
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
