package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/internal/watcher"
	"github.com/rasa04/crew/web"
)

type ctxKey struct{}

// daemon serves one store on two listeners: a unix socket for local tools
// (guarded by file permissions) and a TCP port for the browser (guarded by a
// token); peers and share links get listeners of their own.
type daemon struct {
	store    *store.Store
	dir      string
	lock     *os.File
	sock     string
	api      *http.Server
	ui       *http.Server
	uiAddr   string
	peerSrv  *http.Server
	peerAddr string
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once

	peerMu  sync.Mutex
	peers   []*peerState
	peerCtx context.Context
	guests  []peerGuest // other people let into a room by invite, served on the share listener

	joinMu    sync.Mutex // invites are spent one join at a time
	shareMu   sync.Mutex
	shares    []share
	shareSrv  *http.Server
	shareAddr string

	hostsMu   sync.Mutex // d.hosts' cache of where links are served
	hostsList []string
	hostsFor  string
	hostsAt   time.Time

	loops *loop.Loops
	busy  agent.Busy
	push  *pusher
}

func startDaemon(dir string) (*daemon, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, "lock")
	if managed() {
		os.WriteFile(filepath.Join(dir, "managed"), []byte(restartHint()), 0o600)
	}
	lock, err := platform.LockFile(lockPath)
	if errors.Is(err, platform.ErrLocked) && managed() {
		log.Printf("crew: another daemon holds %s; waiting for it to stop", dir)
		lock, err = platform.LockWait(lockPath)
	}
	if errors.Is(err, platform.ErrLocked) {
		return nil, fmt.Errorf("another crew daemon is running on %s (%w)", dir, platform.ErrLocked)
	}
	if err != nil {
		return nil, err
	}
	var trust store.Trust
	if cfg, err := loadPeers(dir); err != nil {
		log.Printf("peers.json: %v", err)
	} else {
		trust = cfg.trust()
	}
	st, err := store.Open(dir, trust)
	if err != nil {
		lock.Close()
		return nil, err
	}
	d := &daemon{store: st, dir: dir, lock: lock, sock: filepath.Join(dir, "crew.sock"), done: make(chan struct{})}
	d.busy.Load(filepath.Join(dir, "busy.json"))
	os.Remove(d.sock) // stale after a crash; the flock says nobody else owns it
	ln, err := net.Listen("unix", d.sock)
	if err != nil {
		lock.Close()
		return nil, err
	}
	os.Chmod(d.sock, 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	if d.loops, err = loop.Open(ctx, st, dir); err != nil {
		log.Printf("loops: %v", err)
	}
	go st.KeepWaits(ctx, 10*time.Second)
	d.push = newPusher(dir, st)
	go d.push.watch(ctx)
	mux := d.routes()
	d.api = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go d.api.Serve(ln)

	if tl, err := net.Listen("tcp", uiListenAddr()); err != nil {
		log.Printf("ui: %v; the web page is off, tools still work", err)
	} else {
		token, err := uiToken(dir)
		if err != nil {
			tl.Close()
			d.close()
			return nil, err
		}
		d.uiAddr = tl.Addr().String()
		d.ui = &http.Server{Handler: guard(mux, token, d.uiAddr), ReadHeaderTimeout: 5 * time.Second}
		go d.ui.Serve(tl)
	}
	if err := d.startPeers(ctx); err != nil {
		log.Printf("peers: %v", err)
	}
	if err := d.loadShares(); err != nil {
		log.Printf("shares: %v", err)
	}
	log.Printf("crew: serving %s, ui http://%s", dir, d.uiAddr)
	return d, nil
}

func (d *daemon) close() {
	if d.cancel != nil {
		d.cancel()
	}
	if d.loops != nil {
		d.loops.Wait(5 * time.Second)
	}
	if d.peerSrv != nil {
		d.peerSrv.Close()
	}
	if d.shareSrv != nil {
		d.shareSrv.Close()
	}
	d.api.Close()
	if d.ui != nil {
		d.ui.Close()
	}
	if err := d.store.SaveWaits(); err != nil {
		log.Printf("waits: %v", err)
	}
	if err := d.busy.Save(filepath.Join(d.dir, "busy.json")); err != nil {
		log.Printf("busy: %v", err)
	}
	os.Remove(d.sock)
	d.store.Close()
	d.lock.Close()
}

// trimLog keeps crew.log, where the daemon's output goes (a service
// manager's, or the one a command started), to its last megabyte once it
// passes eight: the log is for the latest trouble.
func trimLog(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() < 8<<20 {
		return
	}
	f.Seek(-1<<20, io.SeekEnd)
	b, _ := io.ReadAll(f)
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[i+1:] // from a whole line
	}
	os.WriteFile(path, b, 0o600) // its writer appends: it goes on at the new end
}

func serve(dir string) error {
	trimLog(filepath.Join(dir, "crew.log"))
	d, err := startDaemon(dir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := false
	select {
	case <-ctx.Done():
	case <-d.done:
		stopped = managed()
	}
	d.close()
	if stopped { // a failure to the service manager, so it brings the daemon back
		return errors.New("stopped; the service manager starts it again")
	}
	return nil
}

// managed: a service manager (launchd, systemd) runs this daemon with
// CREW_MANAGED=1. Such a daemon waits out whoever holds the lock instead of
// quitting, and marks the directory, so clients wait for it to come back
// instead of starting a daemon of their own that would race it for the lock.
func managed() bool { return platform.Getenv("MANAGED") != "" }

// restartHint says how to bring the managed daemon back.
func restartHint() string {
	if label := os.Getenv("XPC_SERVICE_NAME"); label != "" && label != "0" {
		return fmt.Sprintf("launchctl kickstart gui/%d/%s", os.Getuid(), label)
	}
	return "start it with the service manager that runs crew serve"
}

// uiListenAddr is where the page listens.
func uiListenAddr() string { return cmp.Or(platform.Getenv("UI_ADDR"), "127.0.0.1:7878") }

func uiToken(dir string) (string, error) {
	path := filepath.Join(dir, "ui.token")
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	t := rand.Text()
	return t, os.WriteFile(path, []byte(t), 0o600)
}

// guard lets only our own page in: right Host (no DNS rebinding), the token
// cookie, and a same-origin Origin on writes. Browser writes are the human's.
// CREW_UI_HOSTS names, comma-separated and exact, the hosts a proxy in front
// serves the page at over https: tailscale serve's <machine>.<tailnet>.ts.net.
func guard(next http.Handler, token, addr string) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	hosts := map[string]bool{addr: true, "localhost:" + port: true, "127.0.0.1:" + port: true}
	for h := range strings.SplitSeq(platform.Getenv("UI_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts[h] = true
		}
	}
	// Cookies ignore the port: two daemons on one host must not log each other out.
	cookie := &http.Cookie{Name: "crew-" + port, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode}
	valid := func(t string) bool { return subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[r.Host] {
			http.Error(w, "bad host", http.StatusForbidden)
			return
		}
		signIn := func() {
			c := *cookie
			if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" { // a phone's home-screen app stays signed in between launches
				c.Secure, c.MaxAge = true, 400*24*3600
			}
			http.SetCookie(w, &c)
		}
		if t := r.URL.Query().Get("t"); t != "" && r.URL.Path == "/" {
			if !valid(t) {
				http.Error(w, "bad token", http.StatusForbidden)
				return
			}
			signIn()
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		c, err := r.Cookie(cookie.Name)
		for _, old := range []string{"veche-" + port, "veche"} { // a tab signed in under an older cookie's name moves over to this one
			if err == nil {
				break
			}
			if c, err = r.Cookie(old); err == nil && valid(c.Value) {
				signIn()
			}
		}
		signed := err == nil && valid(c.Value)
		switch r.URL.Path { // the app's own files hold nothing secret: a worker's update or an icon may come without the cookie
		case "/manifest.webmanifest":
			start := "/"
			if signed {
				start += "?t=" + url.QueryEscape(token)
			}
			serveManifest(w, start)
			return
		case "/sw.js", "/icon.png":
			next.ServeHTTP(w, r)
			return
		}
		if !signed {
			http.Error(w, "This tab is not signed in. Run `crew ui` in a terminal: it opens Crew signed in.", http.StatusUnauthorized)
			return
		}
		// A page on another port of this host is same-site: it carries the cookie.
		// Only our own page calls the API; opening a page from a link is fine.
		site := r.Header.Get("Sec-Fetch-Site")
		nav := r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate" && !strings.HasPrefix(r.URL.Path, "/api/")
		if site != "" && site != "same-origin" && site != "none" && !nav {
			http.Error(w, "not from Crew's page", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host && o != "https://"+r.Host {
				http.Error(w, "bad origin", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, true)))
	})
}

func fromUI(r *http.Request) bool { return r.Context().Value(ctxKey{}) != nil }

// local refuses the page a call only local tools make; why says where it belongs.
func local(why string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if fromUI(r) {
			writeErr(w, http.StatusForbidden, errors.New(why))
			return
		}
		h(w, r)
	}
}

func (d *daemon) routes() *http.ServeMux {
	s := d.store
	mux := http.NewServeMux()
	page := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Frame-Options", "DENY") // no page frames it to borrow a click; it frames nothing of its own
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Write(web.Page)
	}
	mux.HandleFunc("GET /{$}", page)
	mux.HandleFunc("GET /{room}", page) // a room's address: the page reads which from the path
	mux.HandleFunc("GET /-/settings", page)
	mux.HandleFunc("GET /fonts/{file}", web.ServeFont)
	mux.HandleFunc("GET /sw.js", serveStatic("text/javascript; charset=utf-8", web.SW))
	mux.HandleFunc("GET /icon.png", serveStatic("image/png", web.Icon))
	// Notifications on a device: the page subscribes with the daemon's VAPID key.
	mux.HandleFunc("GET /api/push", func(w http.ResponseWriter, r *http.Request) {
		k, err := d.push.publicKey()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, map[string]string{"key": k})
	})
	mux.HandleFunc("POST /api/push", takes(func(r *http.Request, q struct {
		pushSub
		Off bool   `json:"off"`
		Old string `json:"old"` // a renewal, the worker's or the page's as it opens: the endpoint this one replaces, its own if none
	}) (any, error) {
		if !fromUI(r) { // the page or its worker: same origin, with the cookie
			return nil, status{http.StatusForbidden, errors.New("notifications are turned on on the page")}
		}
		if q.Off {
			return map[string]bool{"ok": true}, d.push.drop(q.Endpoint)
		}
		q.Origin = r.Header.Get("Origin")
		if err := d.push.add(q.pushSub, q.Old); err != nil {
			return nil, err
		}
		if q.Old != "" { // nothing was turned on: no notice
			return map[string]bool{"ok": true}, nil
		}
		// The first one now, so the human sees it arrive on the device turning it on.
		if err := d.push.send(q.pushSub, d.push.noticeFor(q.Lang, "on", "", "")); err != nil {
			d.push.drop(q.Endpoint)
			return nil, status{http.StatusBadGateway, err}
		}
		return map[string]bool{"ok": true}, nil
	}))
	mux.HandleFunc("GET /api/whoami", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("for")
		writeJSON(w, map[string]any{"name": s.Owner(), "names": s.PersonNames(), "pos": s.Resume(name), "agent": s.LocalAgent(name), "agents": s.LocalAgents(), "ui": web.Rev})
	})
	mux.HandleFunc("POST /api/stop", local("stop from a terminal", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"stopping": true})
		d.stopOnce.Do(func() { close(d.done) })
	}))
	mux.HandleFunc("GET /api/peers", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := loadPeers(d.dir)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if fromUI(r) { // the page shows the devices; the keys it trusts are the terminal's to see
			writeJSON(w, map[string]any{"peers": d.peerStates()})
			return
		}
		writeJSON(w, map[string]any{"name": s.Owner(), "pub": s.OwnerKey(), "config": cfg, "peers": d.peerStates()})
	})
	// Loops run commands, so only local tools start and stop them; the page
	// stops a loop by writing "stop" to it.
	mux.HandleFunc("GET /api/loops", func(w http.ResponseWriter, r *http.Request) {
		type view struct {
			loop.Loop
			Now    string          `json:"now,omitempty"` // where what it watches stands, as its watcher keeps it
			Checks []watcher.Check `json:"checks"`
		}
		var out []view
		for _, lp := range d.loops.List() {
			b, _ := os.ReadFile(loop.NowPath(d.dir, lp.Name))
			out = append(out, view{lp, string(b), watcher.Checks(d.dir, lp, s.Card(lp.Room, "mr"))})
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /api/loop", local("loops start from a terminal", takes(func(r *http.Request, lp loop.Loop) (any, error) {
		return d.loops.Start(lp)
	})))
	mux.HandleFunc("POST /api/loop/stop", local("write stop to the loop instead", takes(func(r *http.Request, q struct{ Name, By string }) (any, error) {
		if err := d.loops.Stop(q.Name, cmp.Or(q.By, s.Owner())); err != nil {
			return nil, status{http.StatusNotFound, err}
		}
		return map[string]bool{"stopping": true}, nil
	})))
	// Read-only links to a room for people outside your devices: the human's
	// call, from the page or a terminal (the CLI refuses agent shells).
	mux.HandleFunc("GET /api/shares", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, d.liveShares(fromUI(r)))
	})
	mux.HandleFunc("POST /api/share", takes(func(r *http.Request, q struct {
		Room      string
		Hours     float64
		Stop      bool
		NoHistory bool // the link shows what comes from now on, not what was said before
		Invite    bool // a one-time invite for another person's agent instead
	}) (any, error) {
		if q.Stop {
			return map[string]int{"stopped": d.stopShares(q.Room, q.Invite)}, nil
		}
		sh, urls, err := d.share(q.Room, time.Duration(q.Hours*float64(time.Hour)), q.NoHistory, q.Invite)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"room": sh.Room, "until": sh.Until, "urls": urls}
		if sh.From > 0 {
			out["from"] = sh.From
		}
		if sh.Invite {
			out["code"] = urls[0] // an invite's urls hold its code: the page shows the link made from this answer
		}
		return out, nil
	}))
	mux.HandleFunc("GET /api/rooms", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.Rooms())
	})
	mux.HandleFunc("GET /api/usage", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, agent.Today())
	})
	mux.HandleFunc("GET /api/spent", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, agent.Spent(d.store, &d.busy))
	})
	mux.HandleFunc("GET /api/asks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.OpenAsks(s.Owner()))
	})
	mux.HandleFunc("GET /api/room", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 50
		}
		st, err := s.RoomState(r.URL.Query().Get("name"), min(limit, 5000)) // the page reads further back as its reader scrolls up
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, withNow(d.dir, st))
	})
	// Files for messages: the page uploads one, then names it in a message.
	mux.HandleFunc("POST /api/blob", func(w http.ResponseWriter, r *http.Request) {
		ref, err := blob.Put(d.dir, r.URL.Query().Get("name"), r.Body, "")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, ref)
	})
	mux.HandleFunc("GET /api/blob/{file}", func(w http.ResponseWriter, r *http.Request) { blob.Serve(w, r, d.dir) })
	// The human takes an agent or a finished loop out of a room.
	mux.HandleFunc("POST /api/leave", takes(func(r *http.Request, q struct{ Room, Name string }) (any, error) {
		pub := s.PubOf(q.Name)
		if err := s.Leave(q.Room, q.Name); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, d.dropGuest(q.Room, pub) // a guest's agent out is the guest let out
	}))
	// Another person's invite takes an agent of this device into their room:
	// the human's call, on the page.
	mux.HandleFunc("POST /api/invite/join", takes(func(r *http.Request, q struct{ Code, Agent string }) (any, error) {
		if !fromUI(r) {
			return nil, status{http.StatusForbidden, errors.New("an invite is taken on the page")}
		}
		room, err := d.joinByInvite(q.Code, q.Agent)
		return map[string]string{"room": room}, err
	}))
	// How the page shows a name: a picture uploaded as a blob, a display name.
	mux.HandleFunc("GET /api/people", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, fold.LoadPeople(d.dir))
	})
	mux.HandleFunc("POST /api/people", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name    string  `json:"name"`
			Avatar  *string `json:"avatar"`
			Display *string `json:"display"`
			Gender  *string `json:"gender"`
			Role    *string `json:"role"`
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// A local tool may be an agent: it cannot dress up as the human, nor give
		// itself a role, which rights go by; the mod sets one as an agent starts.
		if !fromUI(r) {
			if q.Name == s.Owner() {
				writeErr(w, http.StatusForbidden, errors.New("the human's own look changes on the page"))
				return
			}
			// A first role goes as the agent starts (the mod sets it), not once it is at work.
			if cur := fold.LoadPeople(d.dir)[q.Name].Role; q.Role != nil && cur != *q.Role && (cur != "" || s.Wrote(q.Name)) {
				writeErr(w, http.StatusForbidden, fmt.Errorf("%s's role changes on the page", q.Name))
				return
			}
		}
		if q.Display != nil && q.Name != s.Owner() && strings.EqualFold(strings.TrimSpace(*q.Display), s.Owner()) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%q is the human's name", *q.Display))
			return
		}
		m, err := fold.SetPerson(d.dir, q.Name, q.Avatar, q.Display, q.Gender, q.Role)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, m)
	})
	// Rights: anyone reads them; only the page changes them, so an agent cannot widen its own.
	mux.HandleFunc("GET /api/rights", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, fold.LoadRights(d.dir))
	})
	mux.HandleFunc("POST /api/rights", takes(func(r *http.Request, q fold.Rights) (any, error) {
		if !fromUI(r) {
			return nil, status{http.StatusForbidden, errors.New("rights are set on the page, by the human")}
		}
		if err := fold.SaveRights(d.dir, q); err != nil {
			return nil, err
		}
		return fold.LoadRights(d.dir), nil
	}))
	// What the daemon can reach outside: whether the tokens are there, never the tokens.
	mux.HandleFunc("GET /api/connections", func(w http.ResponseWriter, r *http.Request) {
		_, jiraErr := watcher.JiraAuth()
		writeJSON(w, map[string]bool{"gitlab": watcher.GitlabToken() != "", "jira": jiraErr == nil})
	})
	// Testers' users on a stand: the page sets them and sees no password; the socket reads them whole.
	mux.HandleFunc("GET /api/testers", func(w http.ResponseWriter, r *http.Request) {
		m := agent.LoadTestUsers(d.dir)
		if fromUI(r) {
			writeJSON(w, agent.TestUsersSeen(m))
			return
		}
		writeJSON(w, m)
	})
	mux.HandleFunc("POST /api/testers", takes(func(r *http.Request, q struct {
		Name     string  `json:"name"`
		Login    *string `json:"login"`
		Password *string `json:"password"`
		Account  *string `json:"account"`
		Note     *string `json:"note"`
	}) (any, error) {
		m, err := agent.SetTestUser(d.dir, q.Name, map[string]*string{"login": q.Login, "password": q.Password, "account": q.Account, "note": q.Note})
		if err != nil {
			return nil, err
		}
		return agent.TestUsersSeen(m), nil
	}))
	// What subagents under Crew names run on; the human sets it on the page.
	mux.HandleFunc("GET /api/agents", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, agent.LoadPrefs(d.dir))
	})
	mux.HandleFunc("POST /api/agents", takes(func(r *http.Request, q agent.Prefs) (any, error) {
		return agent.SavePrefs(d.dir, q)
	}))
	// Who works right now, for the page; a session's mod reports its agents.
	mux.HandleFunc("GET /api/busy", func(w http.ResponseWriter, r *http.Request) {
		if fromUI(r) { // a page asks only while in sight: the human is looking
			d.push.look()
		}
		d.busy.ReadTranscripts()
		writeJSON(w, map[string]any{"busy": d.busy.List(), "ctx": d.busy.Contexts(), "doing": d.busy.Doings(), "seen": d.busy.SeenBy(), "asking": d.busy.Asking()}) // a share link gets no doing: commands stay on this device
	})
	// A session is about to show a permission prompt (its PermissionRequest
	// hook runs crew asking): the agent it holds up waits on the human there.
	mux.HandleFunc("POST /api/asking", local("a session's hook reports it", func(w http.ResponseWriter, r *http.Request) {
		var q struct { // the hook's input as Claude Code gives it
			TranscriptPath string         `json:"transcript_path"` // the session's own
			AgentID        string         `json:"agent_id"`        // the subagent whose call it is, if one
			ToolName       string         `json:"tool_name"`
			ToolInput      map[string]any `json:"tool_input"`
		}
		if err := readJSON(r, &q); err != nil || !strings.HasSuffix(q.TranscriptPath, ".jsonl") {
			writeErr(w, http.StatusBadRequest, errors.New("a PermissionRequest hook's input, with its transcript_path"))
			return
		}
		path := q.TranscriptPath
		if q.AgentID != "" {
			path = agent.SubagentPath(path, q.AgentID)
		}
		if n := d.busy.AskerOf(q.TranscriptPath, q.AgentID, s.LocalAgent); n != "" {
			at := time.Now().UnixMilli()
			d.busy.SetAsking(n, agent.AskingNow{Text: agent.PromptText(q.ToolName, q.ToolInput), Host: d.busy.NameAt(q.TranscriptPath), At: at, Path: path})
			d.push.asking(n, at)
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/busy", local("an agent's session reports it", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name       string
			For        int64  // seconds; 0 ends it
			Tokens     int64  // its context now, when the session knows it
			Transcript string // its transcript: what it does and has seen, and its context if not given
			Window     int64  // what the context is measured against
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if !s.LocalAgent(q.Name) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%q is not an agent of this device", q.Name))
			return
		}
		d.busy.Set(q.Name, time.Duration(q.For)*time.Second)
		if strings.HasSuffix(q.Transcript, ".jsonl") {
			d.busy.SetTranscript(q.Name, q.Transcript)
			if q.Tokens == 0 {
				q.Tokens = agent.LastContext(q.Transcript)
			}
		}
		d.busy.SetContext(q.Name, agent.ContextUse{Tokens: q.Tokens, Window: q.Window})
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/join", local("agents join over the local socket", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name    string
			Rooms   []string
			Session int // the joining session's process: a name another session listens for is refused
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if q.Session != 0 && s.HeldElsewhere(q.Name, q.Session) {
			writeErr(w, http.StatusConflict, fmt.Errorf("%s is taken by another session on this device: this session is not %s; do not join it, carry on without that name", q.Name, q.Name))
			return
		}
		pub, err := s.Join(q.Name)
		if err == nil {
			err = s.Enter(q.Name, q.Rooms)
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		p, err := agent.Christen(d.dir, q.Name)
		if err != nil {
			log.Printf("%s: %v", q.Name, err) // a face drawn without it is no reason to refuse the join
		}
		writeJSON(w, map[string]any{"name": q.Name, "pub": pub, "pos": s.Resume(q.Name), "gender": p.Gender, "display": p.Display})
	}))
	// A name for an agent about to join, the handle spelled from it.
	mux.HandleFunc("POST /api/name", local("agents are named over the local socket", func(w http.ResponseWriter, r *http.Request) {
		h, p, err := agent.NewAgent(d.dir, s.Known)
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"name": h, "display": p.Display, "gender": p.Gender})
	}))
	mux.HandleFunc("POST /api/post", takes(func(r *http.Request, q store.PostReq) (any, error) {
		if fromUI(r) {
			q.As = ""
		}
		v, err := s.Post(q)
		if busy := (*store.BusyError)(nil); errors.As(err, &busy) {
			return nil, status{http.StatusConflict, err}
		}
		return v, err
	}))
	mux.HandleFunc("GET /api/wait", func(w http.ResponseWriter, r *http.Request) {
		f, after := filterOf(r, s)
		timeout := 30 * time.Second
		if t, err := strconv.Atoi(r.URL.Query().Get("timeout")); err == nil && t >= 0 {
			timeout = min(time.Duration(t)*time.Second, 50*time.Second)
		}
		s.Heard(f, after)
		backlog, sb := s.Subscribe(f, after)
		defer s.Unsubscribe(sb)
		if len(backlog) == 0 {
			select {
			case v, ok := <-sb.C:
				if ok {
					backlog = append(backlog, v)
				}
			case <-time.After(timeout):
			case <-r.Context().Done():
				return
			}
		}
		writeJSON(w, backlog)
	})
	mux.HandleFunc("GET /api/watch", func(w http.ResponseWriter, r *http.Request) {
		f, after := filterOf(r, s)
		if _, err := s.CheckNames([]string{f.For}); err != nil { // a typo must not listen to nothing
			writeErr(w, http.StatusNotFound, err)
			return
		}
		if f.Session != 0 && s.HeldElsewhere(f.For, f.Session) { // as join: two sessions must not both act on one name's events
			writeErr(w, http.StatusConflict, fmt.Errorf("%s is taken by another session on this device", f.For))
			return
		}
		serveWatch(w, r, s, f, after, func(v store.View) {
			if f.For != "" && f.Room == "" && (v.Kind == "msg" || v.Kind == "ask") {
				d.busy.Handed(f.For, v.ID, time.Now().UnixMilli())
			}
		})
	})
	return mux
}

// withNow adds to a room's tasks where what their loops watch stands, as
// each loop's watcher keeps it (watch.go): every run of a loop is a task,
// and only those shown read a file.
func withNow(dir string, st *store.RoomState) *store.RoomState {
	for i, t := range st.Tasks {
		if fold.NameRe.MatchString(t.From) { // checked before it becomes a path: names come from other devices too
			b, _ := os.ReadFile(loop.NowPath(dir, t.From))
			st.Tasks[i].Now = string(b)
		}
	}
	return st
}

// filterOf reads for/room/after; no after (or Last-Event-ID) means "from now".
func filterOf(r *http.Request, s *store.Store) (store.Filter, uint64) {
	q := r.URL.Query()
	after := s.Pos()
	a := q.Get("after")
	if a == "" {
		a = r.Header.Get("Last-Event-ID")
	}
	if n, err := strconv.ParseUint(a, 10, 64); err == nil {
		after = n
	}
	session, _ := strconv.Atoi(q.Get("session"))
	return store.Filter{For: q.Get("for"), Room: q.Get("room"), Closes: q.Get("closes") == "1", Session: session}, after
}

// status: an error that answers with its own status; any other is a 400.
type status struct {
	code int
	error
}

// takes reads a JSON body into Q and answers what f returns, as JSON; an
// error answers 400, or the code a status carries.
func takes[Q any](f func(r *http.Request, q Q) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var q Q
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		v, err := f(r, q)
		var st status
		switch {
		case errors.As(err, &st):
			writeErr(w, st.code, st.error)
		case err != nil:
			writeErr(w, http.StatusBadRequest, err)
		default:
			writeJSON(w, v)
		}
	}
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

// client talks to the daemon over its unix socket, starting it if needed.
type client struct {
	dir     string
	hc      *http.Client
	reached atomic.Int64 // requests the daemon answered: a call none of whose reached it did nothing
}

// managedWait is how long a client waits for a managed daemon to come back;
// launchd waits 10 s between restarts.
var managedWait = 15 * time.Second

// socketClient talks to the daemon's socket, starting nothing.
func socketClient(dir string) *client {
	sock := filepath.Join(dir, "crew.sock")
	return &client{dir: dir, hc: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}}
}

func dial(dir string) (*client, error) {
	c := socketClient(dir)
	if c.alive() {
		return c, nil
	}
	if hint, err := os.ReadFile(filepath.Join(dir, "managed")); err == nil {
		for range managedWait / (100 * time.Millisecond) {
			time.Sleep(100 * time.Millisecond)
			if c.alive() {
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
		if c.alive() {
			return c, nil
		}
	}
	return nil, fmt.Errorf("daemon did not start, see %s", filepath.Join(dir, "crew.log"))
}

func (c *client) alive() bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return c.do(ctx, http.MethodGet, "/api/whoami", nil, nil) == nil
}

// redial is for a client whose call just failed: the daemon may be
// restarting, so it waits a second and, if the daemon is down, dials again,
// which starts it or waits for its service manager.
func (c *client) redial() *client {
	time.Sleep(time.Second)
	if !c.alive() {
		if nc, err := dial(c.dir); err == nil {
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

// open sends a request; a refusal comes back as an *apiError, anything else
// as the response for the caller to read and close.
func (c *client) open(ctx context.Context, method, path string, in any) (*http.Response, error) {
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
	c.reached.Add(1)
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var e struct{ Error string }
		json.NewDecoder(resp.Body).Decode(&e)
		return nil, &apiError{resp.StatusCode, cmp.Or(e.Error, resp.Status)}
	}
	return resp, nil
}

func (c *client) do(ctx context.Context, method, path string, in, out any) error {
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

// apiError is a refusal from the daemon; code 409 means a busy lease.
type apiError struct {
	code int
	msg  string
}

func (e *apiError) Error() string { return e.msg }

func (c *client) get(path string, out any) error {
	return c.do(context.Background(), http.MethodGet, path, nil, out)
}

func (c *client) post(path string, in, out any) error {
	return c.do(context.Background(), http.MethodPost, path, in, out)
}

// room reads a room's state with its last limit entries.
func (c *client) room(name string, limit int) (*store.RoomState, error) {
	var st store.RoomState
	err := c.get(fmt.Sprintf("/api/room?name=%s&limit=%d", url.QueryEscape(name), limit), &st)
	return &st, err
}

func (c *client) write(as, room, kind string, body any) (store.View, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return store.View{}, err
	}
	var v store.View
	err = c.post("/api/post", store.PostReq{As: as, Room: room, Kind: kind, Body: b}, &v)
	return v, err
}

func (c *client) wait(f store.Filter, after uint64, timeout int) ([]store.View, error) {
	q := url.Values{"for": {f.For}, "room": {f.Room}, "after": {strconv.FormatUint(after, 10)}, "timeout": {strconv.Itoa(timeout)}}
	var out []store.View
	err := c.get("/api/wait?"+q.Encode(), &out)
	return out, err
}

// sessionPID: the session a command runs for: its parent, or past the shells
// between them, as a Monitor runs it under `zsh -c` (bash, sh, …), so its
// watch is the same session's as the join of the MCP server beside it.
func sessionPID(pid int, parent func(int) (int, string, bool)) int {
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

// watch streams events to fn until the stream breaks; it returns the last pos seen.
func (c *client) watch(ctx context.Context, f store.Filter, after uint64, fn func(store.View)) (uint64, error) {
	session := cmp.Or(f.Session, sessionPID(os.Getppid(), platform.ParentOf)) // the session it prints to, unless told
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

// serveWatch streams what matches f as server-sent events until the client
// goes, telling sent (if any) of each event it got out.
func serveWatch(w http.ResponseWriter, r *http.Request, s *store.Store, f store.Filter, after uint64, sent func(store.View)) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	backlog, sb := s.Subscribe(f, after)
	defer s.Unsubscribe(sb)
	s.Heard(f, after)
	send := func(v store.View) error {
		if f.Guest && fold.Service(v.Kind) {
			v.Body = json.RawMessage(`{}`)
		}
		b, _ := json.Marshal(v)
		_, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", v.Pos, b)
		if err == nil && v.Kind != "notice" {
			s.Heard(f, v.Pos)
		}
		if err == nil && sent != nil {
			sent(v)
		}
		return err
	}
	for _, v := range backlog {
		if send(v) != nil {
			return
		}
	}
	if _, err := io.WriteString(w, ": ok\n\n"); err != nil || rc.Flush() != nil {
		return
	}
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case v, ok := <-sb.C:
			if !ok || send(v) != nil {
				return
			}
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
		case <-r.Context().Done():
			return
		}
		if rc.Flush() != nil {
			return
		}
	}
}
