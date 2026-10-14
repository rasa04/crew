package main

// veche gitlab MR_URL prints one line about a merge request, made for a loop:
// the line changes only when something worth a message does — the state, the
// pipeline (and which jobs failed), open threads, conflicts, draft, mergeable.
// The pipeline URL at the end makes every new pipeline a new line. A change
// that asks nothing of the MR's agent (a pipeline started, mergeable came or
// went) starts with "~ ", so the loop posts it without waking anyone.
//
// An MR whose reviewer wrote "аудит ок", or the deployer "." (it is in a
// release), is frozen: a push takes it off the release, so the line says so,
// its conflicts wake nobody, and `veche prepush` refuses to push its branch.
// Inside a loop it also marks the room's card: ship (the audit is Jira's).

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// No redirects: Go would carry PRIVATE-TOKEN to whatever host they name.
var gitlabHTTP = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type gitlabMR struct {
	IID                 int             `json:"iid"`
	State               string          `json:"state"`
	Draft               bool            `json:"draft"`
	HasConflicts        bool            `json:"has_conflicts"`
	DetailedMergeStatus string          `json:"detailed_merge_status"`
	TargetBranch        string          `json:"target_branch"`
	WebURL              string          `json:"web_url"`
	HeadPipeline        *gitlabPipeline `json:"head_pipeline"`
	Author              struct {
		Username string `json:"username"`
	} `json:"author"`
}

type gitlabPipeline struct {
	ID        int64  `json:"id"`
	ProjectID int64  `json:"project_id"` // a fork's pipeline runs in the fork
	Status    string `json:"status"`
	WebURL    string `json:"web_url"`
}

// gitlabLine gives the line, and the card field it settles: ship.
func gitlabLine(mrURL string) (string, map[string]string, error) {
	u, err := url.Parse(mrURL)
	if err != nil || u.Host == "" {
		return "", nil, fmt.Errorf("not a merge request URL: %s", mrURL)
	}
	project, rest, ok := strings.Cut(strings.Trim(u.Path, "/"), "/-/merge_requests/")
	iid, _, _ := strings.Cut(rest, "/")
	if _, err := strconv.Atoi(iid); !ok || project == "" || err != nil {
		return "", nil, fmt.Errorf("not a merge request URL: %s", mrURL)
	}
	token := gitlabToken()
	base := u.Scheme + "://" + u.Host + "/api/v4/projects/"
	api := base + url.PathEscape(project)
	// Without a token a public project still shows the MR and its pipeline;
	// jobs and threads may be closed to anonymous reads, and then go unsaid.
	optional := func(err error) bool { return err != nil && token == "" }
	var mr gitlabMR
	if _, err := gitlabGet(api+"/merge_requests/"+iid, token, &mr); err != nil {
		return "", nil, err
	}
	if mr.State == "merged" { // a stacked MR merges into its parent's branch, not into the main one
		return "merged into " + mr.TargetBranch + " · " + mr.WebURL, map[string]string{"ship": "ok влит в " + mr.TargetBranch}, nil
	}
	if mr.State != "opened" {
		return mr.State + " · " + mr.WebURL, nil, nil
	}
	parts := []string{"opened"}
	p := mr.HeadPipeline
	switch {
	case p == nil:
		parts = append(parts, "no pipeline")
	case p.Status == "failed":
		var jobs []struct {
			Name         string `json:"name"`
			AllowFailure bool   `json:"allow_failure"`
		}
		if _, err := gitlabGet(fmt.Sprintf("%s%d/pipelines/%d/jobs?scope[]=failed&per_page=100", base, p.ProjectID, p.ID), token, &jobs); err != nil && !optional(err) {
			return "", nil, err
		}
		var names []string
		for _, j := range jobs {
			if !j.AllowFailure {
				names = append(names, j.Name)
			}
		}
		if len(names) > 5 {
			names = append(names[:5], fmt.Sprintf("+%d", len(names)-5))
		}
		parts = append(parts, strings.TrimSuffix("pipeline failed: "+strings.Join(names, ", "), ": "))
	case p.Status == "created" || p.Status == "waiting_for_resource" || p.Status == "preparing" || p.Status == "pending" || p.Status == "scheduled":
		parts = append(parts, "pipeline running") // the same news as running: it moves
	default:
		parts = append(parts, "pipeline "+p.Status)
	}
	n, err := mrNotes(api+"/merge_requests/"+iid, token, mr.Author.Username)
	if err != nil && !optional(err) {
		return "", nil, err
	}
	open := n.open
	if open > 0 {
		parts = append(parts, fmt.Sprintf("open threads: %d", open))
	}
	card := map[string]string{}
	switch {
	case n.shipped:
		parts = append(parts, "🔒 в отгрузке")
		card["ship"] = "run точка деплоера"
	case n.auditOK != "":
		parts = append(parts, "🔒 аудит ок")
	}
	frozen := n.shipped || n.auditOK != ""
	if mr.HasConflicts {
		parts = append(parts, "conflicts")
	}
	if mr.Draft {
		parts = append(parts, "draft")
	}
	// While GitLab rechecks after a push the status is transient: keep what
	// the loop said last (VECHE_LAST), or every push would flap mergeable.
	switch mr.DetailedMergeStatus {
	case "mergeable":
		parts = append(parts, "mergeable")
	case "checking", "unchecked", "preparing", "approvals_syncing":
		if strings.Contains(os.Getenv("VECHE_LAST")+" · ", " · mergeable · ") {
			parts = append(parts, "mergeable")
		}
	}
	if p != nil {
		parts = append(parts, p.WebURL)
	}
	line := strings.Join(parts, " · ")
	if !news(mr, p, open, frozen, os.Getenv("VECHE_LAST")) {
		line = "~ " + line
	}
	return line, card, nil
}

type mrNoted struct {
	open    int    // threads waiting on someone, not counting the deployer's mark
	auditOK string // who wrote "аудит ок", when someone other than the author did and no one reopened it since
	shipped bool   // the deployer's "." is on it
}

var auditOKRe = regexp.MustCompile(`(?i)^\s*(кросс-?\s*)?аудит\s+ок(\s|[.!,]|$)`)

// mrNotes reads an MR's threads: the open ones, an audit's ok, the deployer's mark.
func mrNotes(mrAPI, token, author string) (mrNoted, error) {
	var n mrNoted
	okAt, reopened := "", "" // the newest "аудит ок", and the newest open thread a reviewer started
	for page, k := "1", 0; page != "" && k < 20; k++ {
		var threads []struct {
			Notes []struct {
				Body       string `json:"body"`
				System     bool   `json:"system"`
				Resolvable bool   `json:"resolvable"`
				Resolved   bool   `json:"resolved"`
				Created    string `json:"created_at"` // RFC 3339: compared as text
				Author     struct {
					Username string `json:"username"`
				} `json:"author"`
			} `json:"notes"`
		}
		h, err := gitlabGet(mrAPI+"/discussions?per_page=100&page="+page, token, &threads)
		if err != nil {
			return n, err
		}
		for _, t := range threads {
			mark := false
			for i, x := range t.Notes {
				who := x.Author.Username
				if x.System || who == author {
					continue
				}
				if i == 0 && strings.TrimSpace(x.Body) == "." && strings.Contains(who, "deploy") {
					n.shipped, mark = true, true
				}
				if auditOKRe.MatchString(x.Body) && x.Created >= okAt {
					n.auditOK, okAt = who, x.Created
				}
			}
			for _, x := range t.Notes {
				if x.Resolvable && !x.Resolved && !mark {
					n.open++
					if first := t.Notes[0]; first.Author.Username != author && first.Created > reopened {
						reopened = first.Created
					}
					break
				}
			}
		}
		page = h.Get("X-Next-Page")
	}
	if reopened > okAt { // a later round of review: the ok was for what came before
		n.auditOK = ""
	}
	return n, nil
}

// prepush reads what git pushes (its pre-push hook's stdin) to remote and
// names the branches that are frozen, with why; empty when none is.
func prepush(remote string, refs io.Reader) (string, error) {
	host, project, ok := remoteProject(remote)
	if !ok {
		return "", nil // not a GitLab we know how to ask
	}
	token := gitlabToken()
	api := "https://" + host + "/api/v4/projects/" + url.PathEscape(project)
	var why []string
	sc := bufio.NewScanner(refs)
	for sc.Scan() {
		f := strings.Fields(sc.Text()) // <local ref> <local sha> <remote ref> <remote sha>
		if len(f) != 4 || strings.Trim(f[1], "0") == "" || !strings.HasPrefix(f[2], "refs/heads/") {
			continue // a deletion, or not a branch
		}
		branch := strings.TrimPrefix(f[2], "refs/heads/")
		var mrs []gitlabMR
		if _, err := gitlabGet(api+"/merge_requests?state=opened&source_branch="+url.QueryEscape(branch), token, &mrs); err != nil {
			return "", err
		}
		for _, mr := range mrs {
			n, err := mrNotes(fmt.Sprintf("%s/merge_requests/%d", api, mr.IID), token, mr.Author.Username)
			if err != nil {
				return "", err
			}
			switch {
			case n.shipped:
				why = append(why, fmt.Sprintf("%s: в отгрузке (точка деплоера в !%d)", branch, mr.IID))
			case n.auditOK != "":
				why = append(why, fmt.Sprintf("%s: аудит ок от %s в !%d", branch, n.auditOK, mr.IID))
			}
		}
	}
	return strings.Join(why, "\n"), sc.Err()
}

// remoteProject takes a git remote: git@host:group/proj.git, ssh://git@host:port/group/proj.git, https://host/group/proj.git.
func remoteProject(remote string) (host, project string, ok bool) {
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		host, project = u.Hostname(), u.Path
		if u.Scheme == "https" {
			host = u.Host // its API answers on the same port; ssh's port is not the API's
		}
	} else if at, path, found := strings.Cut(remote, ":"); found && !strings.Contains(at, "/") {
		_, host, _ = strings.Cut(at, "@")
		if host == "" {
			host = at
		}
		project = path
	}
	project = strings.TrimSuffix(strings.Trim(project, "/"), ".git")
	return host, project, host != "" && strings.Contains(project, "/")
}

var threadsRe = regexp.MustCompile(`open threads: (\d+)`)

// news tells whether the MR's agent has something to do since the last line:
// a pipeline finished (once per pipeline), more open threads, new conflicts.
func news(mr gitlabMR, p *gitlabPipeline, open int, frozen bool, last string) bool {
	before := 0
	if m := threadsRe.FindStringSubmatch(last); m != nil {
		before, _ = strconv.Atoi(m[1])
	}
	finished := p != nil && (p.Status == "failed" || p.Status == "success")
	return open > before || (mr.HasConflicts && !frozen && !strings.Contains(last, " · conflicts")) ||
		(finished && !(strings.Contains(last, "pipeline "+p.Status) && strings.HasSuffix(last, p.WebURL)))
}

// gitlabToken: GITLAB_TOKEN, or the file ~/.gitlab-token (scope read_api);
// without one only public projects answer.
func gitlabToken() string {
	if t := strings.TrimSpace(os.Getenv("GITLAB_TOKEN")); t != "" {
		return t
	}
	h, _ := os.UserHomeDir()
	b, _ := os.ReadFile(filepath.Join(h, ".gitlab-token"))
	return strings.TrimSpace(string(b))
}

const noToken = "; no token: set GITLAB_TOKEN or put one in ~/.gitlab-token (scope read_api)"

func gitlabGet(u, token string, out any) (http.Header, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := gitlabHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("no connection to %s", req.URL.Host) // one line, the same every time: loops dedupe it
	}
	defer resp.Body.Close()
	hint := ""
	if token == "" {
		hint = noToken
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized && token != "":
		return nil, errors.New("GitLab rejected the token (401)")
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("GitLab: not found or no access (%d)%s", resp.StatusCode, hint)
	case resp.StatusCode >= 300:
		return nil, fmt.Errorf("GitLab: %s", resp.Status)
	}
	return resp.Header, json.NewDecoder(resp.Body).Decode(out)
}
