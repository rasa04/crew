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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// Client talks to the daemon over its unix socket, starting it if needed.
type Client struct {
	Dir     string
	hc      *http.Client
	Reached atomic.Int64 // requests the daemon answered: a call none of whose reached it did nothing
}

// ManagedWait is how long a client waits for a managed daemon to come back;
// launchd waits 10 s between restarts.
var ManagedWait = 15 * time.Second

// Socket talks to the daemon's socket, starting nothing.
func Socket(dir string) *Client {
	sock := filepath.Join(dir, "crew.sock")
	return &Client{Dir: dir, hc: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}}
}

// Dial talks to the daemon of dir: it starts one, or waits for a managed
// one to come back.
func Dial(dir string) (*Client, error) {
	c := Socket(dir)
	if c.Alive() {
		return c, nil
	}
	if hint, err := os.ReadFile(filepath.Join(dir, "managed")); err == nil {
		for range ManagedWait / (100 * time.Millisecond) {
			time.Sleep(100 * time.Millisecond)
			if c.Alive() {
				return c, nil
			}
		}
		return nil, fmt.Errorf("the daemon is down: %s (or delete %s to let crew start it)",
			strings.TrimSpace(string(hint)), filepath.Join(dir, "managed"))
	}
	if err := spawnDaemon(dir); err != nil {
		return nil, err
	}
	for range 60 {
		time.Sleep(50 * time.Millisecond)
		if c.Alive() {
			return c, nil
		}
	}
	return nil, fmt.Errorf("daemon did not start, see %s", filepath.Join(dir, "crew.log"))
}

func (c *Client) Alive() bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return c.do(ctx, http.MethodGet, "/api/whoami", nil, nil) == nil
}

// Redial is for a client whose call just failed: the daemon may be
// restarting, so it waits a second and, if the daemon is down, dials again,
// which starts it or waits for its service manager.
func (c *Client) Redial() *Client {
	time.Sleep(time.Second)
	if !c.Alive() {
		if nc, err := Dial(c.Dir); err == nil {
			return nc
		}
	}
	return c
}

func spawnDaemon(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(dir, "crew.log"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	return platform.StartDetached(exe, []string{"serve"}, dir, logf)
}

// open sends a request; a refusal comes back as an *APIError, anything else
// as the response for the caller to read and close.
func (c *Client) open(ctx context.Context, method, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://crew"+path, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	c.Reached.Add(1)
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var e struct{ Error string }
		json.NewDecoder(resp.Body).Decode(&e)
		return nil, &APIError{resp.StatusCode, cmp.Or(e.Error, resp.Status)}
	}
	return resp, nil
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

func (c *Client) Wait(f store.Filter, after uint64, timeout int) ([]store.View, error) {
	q := url.Values{"for": {f.For}, "room": {f.Room}, "after": {strconv.FormatUint(after, 10)}, "timeout": {strconv.Itoa(timeout)}}
	var out []store.View
	err := c.Get("/api/wait?"+q.Encode(), &out)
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

// Watch streams events to fn until the stream breaks; it returns the last pos seen.
func (c *Client) Watch(ctx context.Context, f store.Filter, after uint64, fn func(store.View)) (uint64, error) {
	session := cmp.Or(f.Session, SessionPID(os.Getppid(), platform.ParentOf)) // the session it prints to, unless told
	q := url.Values{"for": {f.For}, "room": {f.Room}, "after": {strconv.FormatUint(after, 10)}, "session": {strconv.Itoa(session)}}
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
	if err := sc.Err(); err != nil {
		return after, err
	}
	return after, io.ErrUnexpectedEOF
}
