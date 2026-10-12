package main

// veche gitlab MR_URL prints one line about a merge request, made for a loop:
// the line changes only when something worth a message does — the state, the
// pipeline (and which jobs failed), open threads, conflicts, draft, mergeable.
// The pipeline URL at the end makes every new pipeline a new line. A change
// that asks nothing of the MR's agent (a pipeline started, mergeable came or
// went) starts with "~ ", so the loop posts it without waking anyone.

import (
	"encoding/json"
	"errors"
	"fmt"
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
	State               string          `json:"state"`
	Draft               bool            `json:"draft"`
	HasConflicts        bool            `json:"has_conflicts"`
	DetailedMergeStatus string          `json:"detailed_merge_status"`
	TargetBranch        string          `json:"target_branch"`
	WebURL              string          `json:"web_url"`
	HeadPipeline        *gitlabPipeline `json:"head_pipeline"`
}

type gitlabPipeline struct {
	ID        int64  `json:"id"`
	ProjectID int64  `json:"project_id"` // a fork's pipeline runs in the fork
	Status    string `json:"status"`
	WebURL    string `json:"web_url"`
}

func gitlabLine(mrURL string) (string, error) {
	u, err := url.Parse(mrURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("not a merge request URL: %s", mrURL)
	}
	project, rest, ok := strings.Cut(strings.Trim(u.Path, "/"), "/-/merge_requests/")
	iid, _, _ := strings.Cut(rest, "/")
	if _, err := strconv.Atoi(iid); !ok || project == "" || err != nil {
		return "", fmt.Errorf("not a merge request URL: %s", mrURL)
	}
	token := gitlabToken()
	base := u.Scheme + "://" + u.Host + "/api/v4/projects/"
	api := base + url.PathEscape(project)
	// Without a token a public project still shows the MR and its pipeline;
	// jobs and threads may be closed to anonymous reads, and then go unsaid.
	optional := func(err error) bool { return err != nil && token == "" }
	var mr gitlabMR
	if _, err := gitlabGet(api+"/merge_requests/"+iid, token, &mr); err != nil {
		return "", err
	}
	if mr.State == "merged" { // a stacked MR merges into its parent's branch, not into the main one
		return "merged into " + mr.TargetBranch + " · " + mr.WebURL, nil
	}
	if mr.State != "opened" {
		return mr.State + " · " + mr.WebURL, nil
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
			return "", err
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
	open := 0
	for page, n := "1", 0; page != "" && n < 20; n++ {
		var threads []struct {
			Notes []struct {
				Resolvable bool `json:"resolvable"`
				Resolved   bool `json:"resolved"`
			} `json:"notes"`
		}
		h, err := gitlabGet(api+"/merge_requests/"+iid+"/discussions?per_page=100&page="+page, token, &threads)
		if optional(err) {
			break
		}
		if err != nil {
			return "", err
		}
		for _, t := range threads {
			for _, n := range t.Notes {
				if n.Resolvable && !n.Resolved {
					open++
					break
				}
			}
		}
		page = h.Get("X-Next-Page")
	}
	if open > 0 {
		parts = append(parts, fmt.Sprintf("open threads: %d", open))
	}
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
	if !news(mr, p, open, os.Getenv("VECHE_LAST")) {
		line = "~ " + line
	}
	return line, nil
}

var threadsRe = regexp.MustCompile(`open threads: (\d+)`)

// news tells whether the MR's agent has something to do since the last line:
// a pipeline finished (once per pipeline), more open threads, new conflicts.
func news(mr gitlabMR, p *gitlabPipeline, open int, last string) bool {
	before := 0
	if m := threadsRe.FindStringSubmatch(last); m != nil {
		before, _ = strconv.Atoi(m[1])
	}
	finished := p != nil && (p.Status == "failed" || p.Status == "success")
	return open > before || (mr.HasConflicts && !strings.Contains(last, " · conflicts")) ||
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
