package main

// crew gitlab MR_URL watches a merge request for a loop (see watch.go): a
// pipeline that ended, new threads and conflicts wake the MR's agent; the
// rest is said without waking anyone.
//
// An MR whose reviewer wrote "аудит ок", or the deployer "." (it is in a
// release), is frozen: a push takes it off the release, so it is said, its
// conflicts wake nobody, and `crew prepush` refuses to push its branch.
// The track's audit and shipping are the ticket's, from crew jira.

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store"
)

type gitlabMR struct {
	IID                 int             `json:"iid"`
	State               string          `json:"state"`
	Draft               bool            `json:"draft"`
	HasConflicts        bool            `json:"has_conflicts"`
	DetailedMergeStatus string          `json:"detailed_merge_status"`
	TargetBranch        string          `json:"target_branch"`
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

// gitlabLine tells what changed on the MR since the loop last looked: a
// pipeline ended (once a pipeline), threads, the freeze, conflicts, draft,
// mergeable. A pipeline under way is kept, not said; mergeable going (a push
// takes it away for a while) goes unsaid.
// typed: a person named the URL (the loop's command, a terminal), not a card
// an agent wrote; see tokenFor.
func gitlabLine(dir, loop, mrURL string, typed bool) (string, error) {
	u, err := url.Parse(mrURL)
	if err != nil || u.Host == "" || u.User != nil { // https://git.example@evil.example/… reads as git.example, asks evil.example
		return "", fmt.Errorf("not a merge request URL: %s", mrURL)
	}
	project, rest, ok := strings.Cut(strings.Trim(u.Path, "/"), "/-/merge_requests/")
	iid, _, _ := strings.Cut(rest, "/")
	if _, err := strconv.Atoi(iid); !ok || project == "" || err != nil {
		return "", fmt.Errorf("not a merge request URL: %s", mrURL)
	}
	token := tokenFor(u.Host, typed)
	base := u.Scheme + "://" + u.Host + "/api/v4/projects/"
	api := base + url.PathEscape(project)
	// Without a token a public project still shows the MR and its pipeline;
	// jobs and threads may be closed to anonymous reads, and then go unsaid.
	// Any other failure is an error: read as no threads, a blip would close
	// them and the next look open them again, waking the agent.
	optional := func(err error) bool { return token == "" && errors.As(err, new(noAccess)) }
	var mr gitlabMR
	if _, err := gitlabGet(api+"/merge_requests/"+iid, token, &mr); err != nil {
		return "", err
	}
	s := lookBack(dir, loop, mrURL)
	switch mr.State {
	case "merged": // a stacked MR merges into its parent's branch, not into the main one
		return s.tell([]fact{{k: "state", v: "merged", say: "Влит в " + mr.TargetBranch, wake: true}})
	case "closed":
		return s.tell([]fact{{k: "state", v: "closed", say: "Закрыт без вливания", wake: true}})
	case "opened":
	default:
		return "", nil // locked while it merges: the next look tells
	}
	p := mr.HeadPipeline
	pipe := fact{k: "pipeline"}
	if p != nil {
		st := p.Status
		switch st {
		case "created", "waiting_for_resource", "preparing", "pending", "scheduled":
			st = "running"
		}
		pipe.v = fmt.Sprintf("%d %s", p.ID, st)
		ref := fmt.Sprintf("Пайплайн [#%d](%s)", p.ID, p.WebURL)
		switch st {
		case "running": // said when it ends
		case "success":
			pipe.say, pipe.wake = ref+" прошёл", true
		case "failed":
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
			pipe.say, pipe.wake = strings.TrimSuffix(ref+" упал: "+strings.Join(names, ", "), ": "), true
		default:
			pipe.say = ref + ": " + map[string]string{"canceled": "отменён", "skipped": "пропущен", "manual": "ждёт ручного запуска"}[st]
			pipe.say = strings.TrimSuffix(pipe.say, ": ")
		}
	}
	n, err := mrNotes(api+"/merge_requests/"+iid, token, mr.Author.Username)
	if err != nil && !optional(err) {
		return "", err
	}
	threads := fact{k: "threads", say: "Все треды закрыты"}
	if before, _ := strconv.Atoi(s.prev["threads"]); n.open > before && s.prev != nil {
		threads.v, threads.say, threads.wake = strconv.Itoa(n.open), fmt.Sprintf("Новый тред, открытых: %d", n.open), true
	} else if n.open > 0 {
		threads.v, threads.say = strconv.Itoa(n.open), fmt.Sprintf("Открытых тредов: %d", n.open)
	}
	frozen := fact{k: "frozen", say: "Заморозка снята"}
	switch {
	case n.shipped:
		frozen.v, frozen.say = "shipped", "🔒 В отгрузке (точка деплоера): ветку не трогать"
	case n.auditOK != "":
		frozen.v, frozen.say = "audit", "🔒 Аудит ок от "+n.auditOK+": ветку не трогать"
	}
	conflicts := fact{k: "conflicts", say: "Конфликт решён"}
	if mr.HasConflicts {
		conflicts.v, conflicts.say, conflicts.wake = "1", "Конфликт с "+mr.TargetBranch, frozen.v == ""
	}
	draft := fact{k: "draft", say: "Больше не черновик"}
	if mr.Draft {
		draft.v, draft.say = "1", "Черновик"
	}
	// While GitLab rechecks after a push the status is transient: keep what
	// was seen, or every push would flap mergeable.
	mergeable := fact{k: "mergeable"}
	switch mr.DetailedMergeStatus {
	case "mergeable":
		mergeable.v = "1"
	case "checking", "unchecked", "preparing", "approvals_syncing":
		mergeable.v = s.prev["mergeable"]
	}
	if mergeable.v != "" {
		mergeable.say = "Можно вливать"
	}
	return s.tell([]fact{pipe, threads, frozen, conflicts, draft, mergeable})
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

// prepush names the branches pushed to remote that are frozen, with why;
// empty when none is. A branch GitLab fails to answer for is the error, and
// the others are still asked: one found frozen stays found.
func prepush(remote string, branches []string) (string, error) {
	host, project, ok := remoteProject(remote)
	if !ok {
		return "", nil // not a GitLab we know how to ask
	}
	token := tokenFor(host, true) // the remote of the person's own repository
	api := "https://" + host + "/api/v4/projects/" + url.PathEscape(project)
	var why []string
	var failed error
	for _, branch := range branches {
		var mrs []gitlabMR
		if _, err := gitlabGet(api+"/merge_requests?state=opened&source_branch="+url.QueryEscape(branch), token, &mrs); err != nil {
			failed = cmp.Or(failed, err)
			continue
		}
		for _, mr := range mrs {
			n, err := mrNotes(fmt.Sprintf("%s/merge_requests/%d", api, mr.IID), token, mr.Author.Username)
			if err != nil {
				failed = cmp.Or(failed, err)
				continue
			}
			switch {
			case n.shipped:
				why = append(why, fmt.Sprintf("%s: в отгрузке (точка деплоера в !%d)", branch, mr.IID))
			case n.auditOK != "":
				why = append(why, fmt.Sprintf("%s: аудит ок от %s в !%d", branch, n.auditOK, mr.IID))
			}
		}
	}
	return strings.Join(why, "\n"), failed
}

// pushedBranches: the branches a pre-push hook's stdin updates, not the ones it deletes.
func pushedBranches(refs io.Reader) ([]string, error) {
	var out []string
	sc := bufio.NewScanner(refs)
	for sc.Scan() {
		f := strings.Fields(sc.Text()) // <local ref> <local sha> <remote ref> <remote sha>
		if len(f) == 4 && strings.Trim(f[1], "0") != "" && strings.HasPrefix(f[2], "refs/heads/") {
			out = append(out, strings.TrimPrefix(f[2], "refs/heads/"))
		}
	}
	return out, sc.Err()
}

var ticketKeyRe = regexp.MustCompile(`[A-Z][A-Z0-9]+-\d+`)

// inRelease names the pushed branches whose ticket is in a release or
// shipped, by the card of the ticket's room: such a ticket's branches stay
// as they ship, stand branches built from it too.
func inRelease(c *client, branches []string) string {
	var why []string
	for _, b := range branches {
		for _, key := range ticketKeyRe.FindAllString(b, -1) { // a stand branch names every ticket built into it
			if st, err := c.room(key, 1); err == nil {
				if ship := st.Card["ship"]; strings.HasPrefix(ship, "run") || strings.HasPrefix(ship, "ok") {
					why = append(why, fmt.Sprintf("%s: %s в отгрузке (%s), его ветки и стендовые с ним не меняются", b, key, ship))
				}
			}
		}
	}
	return strings.Join(why, "\n")
}

// annulTrack: a push of a task's own branch takes back its AI audit, build
// and e2e, as they were for the code before it; its responsible tells the
// room's people. A step is its owner's to set and anyone's to clear. A room
// owns the branches its card's branch names, whatever key they carry
// (SETTINGS-311's core branch may be feature/SETTINGS-310).
// ponytail: cleared as the push starts, so a push git then refuses clears them too.
func annulTrack(c *client, branches []string) {
	var rooms []store.RoomInfo
	if c.get("/api/rooms", &rooms) != nil {
		return
	}
	names := map[string]string{"ai": "ИИ-аудит", "build": "сборка", "e2e": "e2e"}
	for _, r := range rooms {
		if r.Responsible != "" && r.Track["ai"]+r.Track["build"]+r.Track["e2e"] != "" { // the rest have nothing to take back
			annulOne(c, r.Name, branches, names)
		}
	}
}

// annulOne takes back the track of room, when one of branches is its own.
func annulOne(c *client, room string, branches []string, names map[string]string) {
	st, err := c.room(room, 1)
	if err != nil || st.Card["responsible"] == "" {
		return
	}
	i := slices.IndexFunc(branches, func(b string) bool { return ownBranch(st.Card["branch"], b) })
	if i < 0 {
		return
	}
	b, key := branches[i], room
	fields, gone := map[string]string{}, []string{}
	for _, k := range []string{"ai", "build", "e2e"} {
		if st.Card[k] != "" {
			fields[k] = ""
			gone = append(gone, names[k])
		}
	}
	if len(fields) == 0 {
		return
	}
	as := st.Card["responsible"]
	if _, err := c.write(as, key, "card", fold.CardBody{Fields: fields}); err != nil {
		fmt.Fprintln(os.Stderr, "crew: could not take the track back:", err)
		return
	}
	var people []string
	for _, m := range st.Members {
		if m.Kind == "human" {
			people = append(people, m.Name)
		}
	}
	c.write(as, key, "msg", fold.MsgBody{Text: fmt.Sprintf("Новые коммиты в %s: %s сброшены, нужны заново.", b, strings.Join(gone, ", ")), To: people})
}

// ownBranch: whether a card's branch field ("feature/X-1 @ 1a2b3c (…)") is branch.
func ownBranch(field, branch string) bool {
	for w := range strings.FieldsSeq(field) {
		if strings.Trim(w, "():;,") == branch {
			return true
		}
	}
	return false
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

// gitlabToken: GITLAB_TOKEN, or the file ~/.gitlab-token (scope read_api);
// without one only public projects answer.
func gitlabToken() string { return secret("GITLAB_TOKEN", ".gitlab-token") }

// tokenFor: the GitLab token for host, when it may go there. With
// GITLAB_HOST set (in the daemon's environment: loops run there), the token
// goes to that host alone; unset, to a host a person named, never to one an
// agent put in a card, which a Jira comment may have talked it into.
func tokenFor(host string, typed bool) string {
	if h := os.Getenv("GITLAB_HOST"); h != "" && h != host || h == "" && !typed {
		return ""
	}
	return gitlabToken()
}

func gitlabGet(u, token string, out any) (http.Header, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if token != "" && req.URL.Scheme == "https" { // never in the clear
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	return fetch(req, out, func(resp *http.Response) error {
		switch {
		case resp.StatusCode == http.StatusUnauthorized && token != "":
			return errors.New("GitLab rejected the token (401)")
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound:
			hint := ""
			switch {
			case token == "" && gitlabToken() != "": // held back: a card's URL, GITLAB_HOST unset or another host
				hint = "; the token goes to GITLAB_HOST alone: set it to this host in the daemon's environment"
			case token == "":
				hint = "; no token: set GITLAB_TOKEN or put one in ~/.gitlab-token (scope read_api)"
			}
			return noAccess{fmt.Errorf("GitLab: not found or no access (%d)%s", resp.StatusCode, hint)}
		case resp.StatusCode == http.StatusForbidden:
			return noAccess{fmt.Errorf("GitLab: %s", resp.Status)}
		}
		return fmt.Errorf("GitLab: %s", resp.Status)
	})
}

// noAccess: GitLab does not show it to this token, or to none.
type noAccess struct{ error }
