// Package client talks to the daemon over its unix socket, starting it if
// needed, and prints what it answers as the command line, watch and the MCP
// server show it.
package client

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// Client talks to the daemon over its unix socket, starting it if needed.
type Client struct {
	Dir   string
	hc    *http.Client
	waits bool        // a request that finds the daemon gone, stopped or restarting, waits it out or starts it
	met   atomic.Bool // a daemon answered it
}

// ManagedWait is how long a client waits for a managed daemon to come back: launchd gives the one it stops 5 s to go,
// starts a replaced binary 10 s after its first spawn fails, and the daemon then reads its journal.
var ManagedWait = 20 * time.Second

// Socket talks to the daemon's socket, starting nothing.
func Socket(dir string) *Client {
	sock := filepath.Join(dir, "crew.sock")
	return &Client{Dir: dir, hc: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}}
}

// Dial talks to the daemon of dir, starting one if there is none; so does each
// request of its client later on: a daemon restarting is waited out.
func Dial(dir string) (*Client, error) {
	c := Later(dir)
	if err := c.up(); err != nil {
		return nil, err
	}
	return c, nil
}

// Later is Dial that does not wait for the daemon here: the first request does.
func Later(dir string) *Client {
	c := Socket(dir)
	c.waits = true
	return c
}

// up returns once the daemon answers: it starts one, or waits for a managed
// one to come back.
func (c *Client) up() error {
	switch err := c.ping(); {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrPermission): // Codex's sandbox: the daemon may well be up, and one started from in there could not serve
		return fmt.Errorf("no access to %s: a command in a sandbox has no Crew, run crew outside it (%w)", filepath.Join(c.Dir, "crew.sock"), err)
	}
	if _, err := os.Stat(c.Dir); c.met.Load() && errors.Is(err, os.ErrNotExist) { // a session outlives it: an empty Crew, of a new key, would stand where the person is about to put a copy back
		return fmt.Errorf("%s is gone, moved away or removed; no new one is started for a session that knew it", c.Dir)
	}
	log := filepath.Join(c.Dir, "crew.log")
	if hint, err := os.ReadFile(filepath.Join(c.Dir, "managed")); err == nil {
		for end := time.Now().Add(ManagedWait); time.Now().Before(end); { // by the clock: one that hangs is a second to ask
			time.Sleep(50 * time.Millisecond)
			if c.Alive() {
				return nil
			}
		}
		return fmt.Errorf("the daemon is down: %s (or delete %s to let crew start it); %s ends: %s",
			strings.TrimSpace(string(hint)), filepath.Join(c.Dir, "managed"), log, lastLine(log))
	}
	pause := 300 * time.Millisecond
	for end := time.Now().Add(startWait); time.Now().Before(end); pause *= 2 {
		ended, err := spawnDaemon(c.Dir, log)
		if err != nil {
			return err
		}
		for again := end; time.Now().Before(again); {
			time.Sleep(50 * time.Millisecond)
			if c.Alive() {
				return nil
			}
			select {
			case err := <-ended:
				if err != nil {
					return fmt.Errorf("daemon did not start: %s (%s)", lastLine(log), log)
				}
				// Another holds the folder: up in a moment, or on its way out, and one is started again, by the clock too.
				if again = time.Now().Add(pause); again.After(end) {
					again = end
				}
			default:
			}
		}
	}
	return fmt.Errorf("the daemon did not answer in %s, see %s", startWait, log)
}

// startWait is how long a client waits for the daemon it started: a big
// folder takes seconds to read, on a slow disk more.
var startWait = 30 * time.Second

// spokenRe: a line the daemon said of itself, or what the Go runtime says it fell of: not one of the trace after it.
var spokenRe = regexp.MustCompile(`(?m)^(crew|panic|fatal error|SIG[A-Z]+|\d{4}/\d\d/\d\d [\d:]{8}).*$`)

// lastLine: what the daemon that just ended said of it.
func lastLine(log string) string {
	b, _ := os.ReadFile(log)
	said := spokenRe.FindAll(b, -1)
	if len(said) == 0 {
		said = [][]byte{bytes.TrimSpace(b)}
	}
	return strings.TrimPrefix(string(said[len(said)-1]), "crew: ")
}

func (c *Client) Alive() bool { return c.ping() == nil }

func (c *Client) ping() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return (&Client{hc: c.hc}).do(ctx, http.MethodGet, "/api/whoami", nil, nil)
}

func spawnDaemon(dir, log string) (<-chan error, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logf, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	os.Setenv("CREW_HOME", dir) // relative here, or from no HOME at all, it would name another folder there
	return platform.StartDetached(exe, []string{"serve"}, dir, logf)
}

// open sends a request; a refusal comes back as an *APIError, anything else
// as the response for the caller to read and close.
func (c *Client) open(ctx context.Context, method, path string, in any) (*http.Response, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	ask := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, "http://crew"+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		return c.hc.Do(req)
	}
	resp, err := ask()
	// It reached no daemon, so nothing is done yet; a read cut in the middle has nothing to do twice.
	if c.waits && err != nil && ctx.Err() == nil && (unsent(err) || method == http.MethodGet) {
		if err := c.up(); err != nil {
			return nil, err
		}
		resp, err = ask()
	}
	if err != nil {
		if method == http.MethodPost && !unsent(err) {
			return nil, fmt.Errorf("the daemon stopped in the middle of this call: it may have been done, look before you repeat it (%w)", err)
		}
		return nil, err
	}
	c.met.Store(true)
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var e struct{ Error string }
		json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) { // each refusal of its own has words
			e.Error = "the daemon at work is another build of Crew, an older one most likely, and does not know this yet: crew stop, and the next command starts the new one"
		}
		return nil, &APIError{resp.StatusCode, cmp.Or(e.Error, resp.Status)}
	}
	return resp, nil
}

// unsent: no daemon had the request: none was there to dial, or the last one closed the connection kept for the next
// call before this one was on it, which net/http tells by these words alone.
func unsent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" || strings.HasSuffix(err.Error(), "http: server closed idle connection")
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	resp, err := c.open(ctx, method, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// APIError is a refusal from the daemon; Code 409 means a busy lease.
type APIError struct {
	Code int
	msg  string
}

func (e *APIError) Error() string { return e.msg }

func (c *Client) Get(path string, out any) error {
	return c.do(context.Background(), http.MethodGet, path, nil, out)
}

func (c *Client) Post(path string, in, out any) error {
	return c.do(context.Background(), http.MethodPost, path, in, out)
}

// Room reads a Room's state with its last limit entries.
func (c *Client) Room(name string, limit int) (*store.RoomState, error) {
	var st store.RoomState
	err := c.Get(fmt.Sprintf("/api/room?name=%s&limit=%d", url.QueryEscape(name), limit), &st)
	return &st, err
}

// Thread: the thread an entry of a room is in, from its root on.
func (c *Client) Thread(room, id string) ([]store.View, error) {
	var vs []store.View
	err := c.Get(fmt.Sprintf("/api/thread?name=%s&id=%s", url.QueryEscape(room), url.QueryEscape(id)), &vs)
	return vs, err
}

func (c *Client) Write(as, room, kind string, body any) (store.View, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return store.View{}, err
	}
	var v store.View
	err = c.Post("/api/post", store.PostReq{As: as, Room: room, Kind: kind, Body: b}, &v)
	return v, err
}

func (c *Client) Wait(ctx context.Context, f store.Filter, after uint64, timeout int) ([]store.View, error) {
	q := url.Values{"for": {f.For}, "room": {f.Room}, "after": {strconv.FormatUint(after, 10)}, "timeout": {strconv.Itoa(timeout)}, "session": {strconv.Itoa(f.Session)}}
	var out []store.View
	err := c.do(ctx, http.MethodGet, "/api/wait?"+q.Encode(), nil, &out)
	return out, err
}

// SessionPID: the session a command runs for: its parent, or past the shells
// between them, as a Monitor runs it under `zsh -c` (bash, sh, …), so its
// watch is the same session's as the join of the MCP server beside it.
func SessionPID(pid int, parent func(int) (int, string, bool)) int {
	for range 8 { // a shell in a shell in a shell is already a lot
		ppid, name, ok := parent(pid)
		if !ok || ppid <= 1 || !shells[strings.TrimPrefix(filepath.Base(name), "-")] { // "-zsh": a login shell
			break
		}
		pid = ppid
	}
	return pid
}

var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "fish": true, "ksh": true}

// Watch streams events to fn until the stream breaks, an io.ErrUnexpectedEOF; it returns the last pos seen.
func (c *Client) Watch(ctx context.Context, f store.Filter, after uint64, fn func(store.View)) (uint64, error) {
	session := cmp.Or(f.Session, SessionPID(os.Getppid(), platform.ParentOf)) // the session it prints to, unless told
	q := url.Values{"for": {f.For}, "room": {f.Room}, "after": {strconv.FormatUint(after, 10)}, "session": {strconv.Itoa(session)}}
	if f.Acks {
		q.Set("acks", "1")
	}
	resp, err := c.open(ctx, http.MethodGet, "/api/watch?"+q.Encode(), nil)
	if err != nil {
		return after, err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var v store.View
		if json.Unmarshal([]byte(data), &v) == nil {
			after = v.Pos
			fn(v)
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() != nil {
		return after, err
	}
	return after, io.ErrUnexpectedEOF
}
