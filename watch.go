package main

// A watcher (veche gitlab, veche jira) run by a loop says what changed since
// its last run, a line a change, in words for people. What it saw it keeps in
// a file per loop, and where things stand now, in the same words, beside it
// (<loop>.now): the page shows that for the watch. Its first run, and a run
// outside a loop, say all there is, waking nobody. A change that asks nothing
// of the agent starts with "~ "; nothing new is no output, and the loop stays
// quiet and slows down.

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// No redirects: Go would carry GitLab's PRIVATE-TOKEN to whatever host they
// name. A dial gives up before the client does, so a host out of reach (the
// VPN off) reads as a failed dial, not as a slow answer.
var watchHTTP = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: func() http.RoundTripper {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		return t
	}(),
}

// fetch asks a watched host for JSON. A host it cannot reach is offline: the
// loop holds without a word. Anything else that fails is an error the loop
// reports once it lasts; a status of 300 and up is refused's to put in words.
func fetch(req *http.Request, out any, refused func(*http.Response) error) (http.Header, error) {
	resp, err := watchHTTP.Do(req)
	var dns *net.DNSError
	var op *net.OpError
	if errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial" {
		return nil, offline(req.URL.Host)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, refused(resp)
	}
	return resp.Header, json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

// secret: the variable env, or else the file of that name in the home directory.
func secret(env, file string) string {
	if v := strings.TrimSpace(os.Getenv(env)); v != "" {
		return v
	}
	h, _ := os.UserHomeDir()
	b, _ := os.ReadFile(filepath.Join(h, file))
	return strings.TrimSpace(string(b))
}

// fact: one thing a watcher sees. An empty value is the thing gone, said only
// when it was there before.
type fact struct {
	k, v string // what, and its value: a new value is news
	say  string // the line telling it; empty, kept but not said
	wake bool   // the change is the agent's to act on
	news bool   // an event, like a comment: said when it comes, no part of where things stand
}

type seen struct {
	path string            // empty outside a loop
	what string            // the URL it watches
	prev map[string]string // nil: nothing seen yet
}

// watchedKey keeps, among the facts seen, the URL they are of: a loop named
// again for another MR or ticket starts with a first look, not with a diff
// against what its namesake saw.
const watchedKey = "@"

// nowPath: where a loop's watcher keeps where things stand.
func nowPath(dir, loop string) string { return filepath.Join(dir, "watch", loop+".now") }

// lookBack: what the loop's watcher saw of what last time; outside a loop
// (no loop) nothing.
func lookBack(dir, loop, what string) seen {
	if !nameRe.MatchString(loop) {
		return seen{}
	}
	s := seen{path: filepath.Join(dir, "watch", loop+".json"), what: what}
	if b, err := os.ReadFile(s.path); err == nil {
		json.Unmarshal(b, &s.prev)
	}
	if w, ok := s.prev[watchedKey]; ok && w != what { // older files have no URL: taken as this one's
		s.prev = nil
	}
	return s
}

// watches tells a loop whose command is a watcher: it says only what changed,
// so the same line twice is news twice: one keeps what it saw, or (veche
// task, whose parts keep theirs) where things stand.
func watches(dir, loop string) bool {
	_, err := os.Stat(filepath.Join(dir, "watch", loop+".json"))
	_, now := os.Stat(nowPath(dir, loop))
	return err == nil || now == nil
}

// tell gives the lines for what changed and keeps what is seen now.
func (s seen) tell(facts []fact) (string, error) {
	now := map[string]string{watchedKey: s.what}
	var lines, stands []string
	wake := false
	for _, f := range facts {
		now[f.k] = f.v
		if f.v != "" && f.say != "" && !f.news {
			stands = append(stands, f.say)
		}
		switch was := s.prev[f.k]; {
		case f.say == "" || was == f.v && s.prev != nil:
		case s.prev == nil: // the first look: what there is
			if f.v != "" {
				lines = append(lines, f.say)
			}
		default:
			lines = append(lines, f.say)
			wake = wake || f.wake
		}
	}
	if s.path != "" {
		b, _ := json.Marshal(now)
		os.MkdirAll(filepath.Dir(s.path), 0o700)
		if err := os.WriteFile(s.path+".tmp", b, 0o600); err != nil {
			return "", err
		}
		if err := os.Rename(s.path+".tmp", s.path); err != nil {
			return "", err
		}
		os.WriteFile(strings.TrimSuffix(s.path, ".json")+".now", []byte(strings.Join(stands, "\n")), 0o600)
	}
	out := strings.Join(lines, "\n")
	if out != "" && !wake {
		out = "~ " + out
	}
	return out, nil
}
