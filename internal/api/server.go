// Package api is the daemon: it serves one store to local tools over a unix
// socket and to the page over HTTP, runs this device's loops, syncs with its
// peers, serves read-only links and invites, and pushes notifications.
package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rasa04/crew/internal/flow"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/scheme"
	"github.com/rasa04/crew/internal/store"
	"github.com/rasa04/crew/web"
)

type ctxKey struct{}

// Daemon serves one store on two listeners: a unix socket for local tools
// (guarded by file permissions) and a TCP port for the browser (guarded by a
// token); peers and share links get listeners of their own.
type Daemon struct {
	Store    *store.Store
	Dir      string
	lock     *os.File
	sock     string
	api      *http.Server
	ui       *http.Server
	uiAddr   string
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once

	peers *peer.Node

	joinMu    sync.Mutex // invites are spent one join at a time
	shareMu   sync.Mutex
	shares    []Share
	viewers   map[string]map[string]int64 // a read-only link's token → its tabs in sight now → when they last said so
	shareSrv  *http.Server
	shareAddr string

	hostsMu   sync.Mutex // d.hosts' cache of where links are served
	hostsList []string
	hostsFor  string
	hostsAt   time.Time

	loops *loop.Loops
	busy  agent.Busy
	push  *pusher
	auth  *auth

	schemeMu   sync.Mutex // the last scheme built, kept a little: it walks the disk
	schemeRoot string
	schemeAt   time.Time
	schemeOut  scheme.Scheme
}

func Start(dir string) (*Daemon, error) {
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
	if cfg, err := peer.LoadConfig(dir); err != nil {
		log.Printf("peers.json: %v", err)
	} else {
		trust = cfg.Trust()
	}
	fl := flow.Load(flow.Config())
	if len(fl.Track) > 0 { // a task's way is the plugins' to name
		fold.TrackSteps = nil
		for _, s := range fl.Track {
			fold.TrackSteps = append(fold.TrackSteps, s.Step)
		}
	}
	fold.CardFields = nil
	for _, c := range fl.Card {
		fold.CardFields = append(fold.CardFields, c.Field)
	}
	st, err := store.Open(dir, trust)
	if err != nil {
		lock.Close()
		return nil, err
	}
	d := &Daemon{Store: st, Dir: dir, lock: lock, sock: filepath.Join(dir, "crew.sock"), done: make(chan struct{}), peers: peer.New(st, dir)}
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
	go d.sweepNightly(ctx)
	setUpPipeline(st, flow.Load(flow.Config()))
	d.push = newPusher(dir, st)
	go d.push.watch(ctx)
	d.auth = loadAuth(dir)
	mux := d.routes()
	d.api = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go d.api.Serve(ln)

	if tl, err := net.Listen("tcp", UIAddr()); err != nil {
		log.Printf("ui: %v; the web page is off, tools still work", err)
	} else {
		token, err := uiToken(dir)
		if err != nil {
			tl.Close()
			d.Close()
			return nil, err
		}
		d.uiAddr = tl.Addr().String()
		d.ui = &http.Server{Handler: guard(mux, token, d.uiAddr, d.auth), ReadHeaderTimeout: 5 * time.Second}
		go d.ui.Serve(tl)
	}
	if err := d.peers.Start(ctx); err != nil {
		log.Printf("peers: %v", err)
	}
	if err := d.loadShares(); err != nil {
		log.Printf("shares: %v", err)
	}
	log.Printf("crew: serving %s, ui http://%s", dir, onLoopback(d.uiAddr))
	return d, nil
}

func (d *Daemon) Close() {
	if d.cancel != nil {
		d.cancel()
	}
	if d.loops != nil {
		d.loops.Wait(5 * time.Second)
	}
	d.peers.Close()
	if d.shareSrv != nil {
		d.shareSrv.Close()
	}
	d.api.Close()
	if d.ui != nil {
		d.ui.Close()
	}
	if err := d.Store.SaveWaits(); err != nil {
		log.Printf("waits: %v", err)
	}
	if err := d.busy.Save(filepath.Join(d.Dir, "busy.json")); err != nil {
		log.Printf("busy: %v", err)
	}
	os.Remove(d.sock)
	d.Store.Close()
	d.lock.Close()
}

// Done is closed once a stop is asked (crew stop, a peer edit): Serve then
// closes the daemon.
func (d *Daemon) Done() <-chan struct{} { return d.done }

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

func Serve(dir string) error {
	trimLog(filepath.Join(dir, "crew.log"))
	d, err := Start(dir)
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
	d.Close()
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

// UIAddr is where the page listens: every interface, so other devices of the
// network and the tailnet sign in to it (the guard keeps the rest out);
// 127.0.0.1:7878 keeps it to this machine.
func UIAddr() string { return cmp.Or(platform.Getenv("UI_ADDR"), ":7878") }

// UILocal is where this machine opens the page: UIAddr, at localhost when it
// listens on loopback or every interface: a secure context, where passkeys work.
func UILocal() string { return onLoopback(UIAddr()) }

func onLoopback(addr string) string {
	host, port, _ := net.SplitHostPort(addr)
	if ip := net.ParseIP(host); host == "" || ip != nil && (ip.IsUnspecified() || ip.IsLoopback()) {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}

func uiToken(dir string) (string, error) {
	path := filepath.Join(dir, "ui.token")
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		return strings.TrimSpace(string(b)), nil
	}
	t := rand.Text()
	return t, os.WriteFile(path, []byte(t), 0o600)
}

// guard lets only our own page in: a request from this machine, a private
// network or the tailnet, at a Host of ours (no DNS rebinding), signed in by
// the token cookie or a session of the account (auth.go), from our own origin
// on the login and every write. Browser writes are the human's.
// CREW_UI_HOSTS names, comma-separated and exact, the hosts a proxy in front
// serves the page at over https: tailscale serve's <machine>.<tailnet>.ts.net.
func guard(next http.Handler, token, addr string, a *auth) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	hosts := newHostCheck(addr)
	// Cookies ignore the port: two daemons on one host must not log each other out.
	cookie := &http.Cookie{Name: "crew-" + port, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode}
	a.cookie = "crew-s-" + port
	valid := func(t string) bool { return subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nearRequest(r) {
			http.Error(w, "Crew answers this machine, its networks and its tailnet only", http.StatusForbidden)
			return
		}
		if !hosts.ok(r.Host) {
			http.Error(w, "bad host", http.StatusForbidden)
			return
		}
		signIn := func() {
			c := *cookie
			if secure(r) { // a phone's home-screen app stays signed in between launches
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
		byToken, sess := err == nil && valid(c.Value), ""
		if !byToken {
			sess = a.session(w, r)
		}
		switch r.URL.Path { // the app's own files hold nothing secret: a worker's update or an icon may come without the cookie
		case "/manifest.webmanifest":
			start := "/"
			if byToken { // a session's device signs in again by its password: the token is not given out
				start += "?t=" + url.QueryEscape(token)
			}
			serveManifest(w, start)
			return
		case "/sw.js", "/icon.png":
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/fonts/") { // the login is drawn in Crew's own typeface
			next.ServeHTTP(w, r)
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
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/login": // the page asks whether to show its login, and what it says
			writeJSON(w, map[string]bool{"in": byToken || sess != "", "set": a.isSet()})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/login":
			a.login(w, r)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/login/passkey/begin":
			takes(func(r *http.Request, _ struct{}) (any, error) { return a.passkeyOptions(r, false) })(w, r)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/login/passkey":
			takes(func(r *http.Request, c credential) (any, error) {
				if err := a.checkPasskey(r, c); err != nil {
					if d := a.wait("addr:" + clientIP(r).String()); d > 0 { // the page counts the wait down, as the password's
						w.Header().Set("Retry-After", strconv.Itoa(int(d/time.Second)+1))
					}
					return nil, err
				}
				a.signIn(w, r)
				return map[string]bool{"ok": true}, nil
			})(w, r)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/logout":
			a.signOut(w, r)
			c := *cookie
			c.Value, c.MaxAge = "", -1
			http.SetCookie(w, &c)
			writeJSON(w, map[string]bool{"ok": true})
			return
		}
		if !byToken && sess == "" {
			if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") {
				loginPage(w)
				return
			}
			http.Error(w, "This tab is not signed in. Sign in on Crew's page, or run `crew ui` in a terminal: it opens Crew signed in.", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	})
}

func fromUI(r *http.Request) bool { return r.Context().Value(ctxKey{}) != nil }

// sessionOf: the page's session, "" for one signed in by the token or a local tool.
func sessionOf(r *http.Request) string { s, _ := r.Context().Value(ctxKey{}).(string); return s }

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

func (d *Daemon) routes() *http.ServeMux {
	s := d.Store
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
	// The account other devices sign in as (auth.go): its username and sessions.
	mux.HandleFunc("GET /api/account", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, d.auth.view(sessionOf(r)))
	})
	// Set from the page, the current password first once there is one, or by
	// crew password in the human's terminal (the CLI refuses agent shells);
	// every other session ends.
	mux.HandleFunc("POST /api/account", takes(func(r *http.Request, q struct{ User, Password, Old string }) (any, error) {
		if fromUI(r) && d.auth.isSet() {
			if err := d.auth.checkPassword(r, d.auth.view("")["user"].(string), q.Old); err != nil {
				return nil, err
			}
		}
		if err := d.auth.setPassword(q.User, q.Password, sessionOf(r)); err != nil {
			return nil, err
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	mux.HandleFunc("POST /api/account/revoke", takes(func(r *http.Request, q struct{ ID string }) (any, error) {
		if !d.auth.revoke(q.ID) {
			return nil, status{http.StatusNotFound, errors.New("no such session")}
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	// Passkeys (passkey.go): the options navigator.credentials.create takes,
	// the credential it made, and removing one; they log in at /api/login/passkey.
	// The page asks the password first: a session alone leaves no key behind
	// that outlives the password's change (its challenge is the only way in).
	mux.HandleFunc("POST /api/passkey/begin", takes(func(r *http.Request, q struct{ Password string }) (any, error) {
		if fromUI(r) && d.auth.isSet() {
			if err := d.auth.checkPassword(r, d.auth.view("")["user"].(string), q.Password); err != nil {
				return nil, err
			}
		}
		return d.auth.passkeyOptions(r, true)
	}))
	mux.HandleFunc("POST /api/passkey", takes(func(r *http.Request, c credential) (any, error) {
		if err := d.auth.addPasskey(r, c); err != nil {
			return nil, err
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	mux.HandleFunc("POST /api/passkey/remove", takes(func(r *http.Request, q struct{ ID string }) (any, error) {
		if !d.auth.removePasskey(q.ID) {
			return nil, status{http.StatusNotFound, errors.New("no such passkey")}
		}
		return d.auth.view(sessionOf(r)), nil
	}))
	// Where other devices open this page and sign in.
	mux.HandleFunc("GET /api/addresses", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, uiURLs(d.uiAddr))
	})
	mux.HandleFunc("POST /api/stop", local("stop from a terminal", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"stopping": true})
		d.stopOnce.Do(func() { close(d.done) })
	}))
	mux.HandleFunc("GET /api/peers", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := peer.LoadConfig(d.Dir)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if fromUI(r) { // the page shows the devices; the keys it trusts are the terminal's to see
			writeJSON(w, map[string]any{"peers": d.peers.States()})
			return
		}
		writeJSON(w, map[string]any{"name": s.Owner(), "pub": s.OwnerKey(), "config": cfg, "peers": d.peers.States()})
	})
	// A device of this person's joins by a code another gives: the human's
	// call, from a terminal (the CLI refuses agent shells).
	mux.HandleFunc("POST /api/peer/invite", local("a device is invited from a terminal", func(w http.ResponseWriter, r *http.Request) {
		code, err := d.peers.InviteDevice()
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]string{"code": code})
	}))
	mux.HandleFunc("POST /api/peer/join", local("a device joins from a terminal", takes(func(r *http.Request, q struct{ Code string }) (any, error) {
		return d.peers.JoinDevice(q.Code)
	})))
	// Loops run commands, so only local tools start and stop them; the page
	// stops a loop by writing "stop" to it.
	mux.HandleFunc("GET /api/loops", func(w http.ResponseWriter, r *http.Request) {
		type view struct {
			loop.Loop
			Now    string       `json:"now,omitempty"` // where what it watches stands, as its watcher keeps it
			Checks []loop.Check `json:"checks"`
			Next   int64        `json:"next"` // its next look (unix ms): the soonest of what it asks, at its next run
		}
		var out []view
		for _, lp := range d.loops.List() {
			b, _ := os.ReadFile(loop.NowPath(d.Dir, lp.Name))
			cs, run := loop.Checks(d.Dir, lp), max(lp.Ran+lp.Pace().Milliseconds(), time.Now().UnixMilli())
			next := int64(0)
			for _, c := range cs {
				if at := max(c.Next, run); next == 0 || at < next { // a check due before the run is asked at the run
					next = at
				}
			}
			out = append(out, view{lp, string(b), cs, cmp.Or(next, run)})
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /api/loop", local("loops start from a terminal", takes(func(r *http.Request, lp loop.Loop) (any, error) {
		return d.loops.Start(lp)
	})))
	mux.HandleFunc("POST /api/loop/cmd", local("loops change from a terminal", takes(func(r *http.Request, q struct {
		Name string
		Cmd  []string
		Dir  string
	}) (any, error) {
		return d.loops.Repoint(q.Name, q.Cmd, q.Dir)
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
		Tree      bool // the folder the room heads goes with it
	}) (any, error) {
		if q.Stop {
			return map[string]int{"stopped": d.stopShares(q.Room, q.Invite)}, nil
		}
		sh, urls, err := d.share(q.Room, time.Duration(q.Hours*float64(time.Hour)), q.NoHistory, q.Invite, q.Tree)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"room": sh.Room, "until": sh.Until, "urls": urls}
		if sh.From > 0 {
			out["from"] = sh.From
		}
		if sh.Tree {
			out["tree"] = true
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
		writeJSON(w, agent.Spent(d.Store, &d.busy))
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
		writeJSON(w, withNow(d.Dir, st))
	})
	mux.HandleFunc("GET /api/thread", func(w http.ResponseWriter, r *http.Request) {
		vs, err := s.Thread(r.URL.Query().Get("name"), r.URL.Query().Get("id"))
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, vs)
	})
	mux.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
		hits, err := s.Search(r.URL.Query().Get("name"), r.URL.Query().Get("q"), 500)
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, hits)
	})
	// Files for messages: the page uploads one, then names it in a message.
	mux.HandleFunc("POST /api/blob", func(w http.ResponseWriter, r *http.Request) {
		ref, err := blob.Put(d.Dir, r.URL.Query().Get("name"), r.Body, "")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, ref)
	})
	mux.HandleFunc("GET /api/blob/{file}", func(w http.ResponseWriter, r *http.Request) { blob.Serve(w, r, d.Dir) })
	// A room's card scheme=auto:DIR: the page draws what is found under DIR now.
	mux.HandleFunc("GET /api/scheme", func(w http.ResponseWriter, r *http.Request) {
		home, _ := os.UserHomeDir()
		root, err := scheme.Root(r.URL.Query().Get("root"), home)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, d.scheme(root, home))
	})
	// The human takes an agent or a finished loop out of a room.
	mux.HandleFunc("POST /api/leave", takes(func(r *http.Request, q struct{ Room, Name string }) (any, error) {
		pub := s.PubOf(q.Name)
		if err := s.Leave(q.Room, q.Name); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, d.peers.DropGuest(q.Room, pub) // a guest's agent out is the guest let out
	}))
	// Another person's invite takes an agent of this device into their room:
	// the human's call, on the page.
	mux.HandleFunc("POST /api/invite/join", takes(func(r *http.Request, q struct{ Code, Agent string }) (any, error) {
		if !fromUI(r) {
			return nil, status{http.StatusForbidden, errors.New("an invite is taken on the page")}
		}
		room, err := d.peers.JoinByInvite(q.Code, q.Agent)
		return map[string]string{"room": room}, err
	}))
	// How the page shows a name: a picture uploaded as a blob, a display name.
	mux.HandleFunc("GET /api/people", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, fold.LoadPeople(d.Dir))
	})
	mux.HandleFunc("POST /api/people", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name    string  `json:"name"`
			Avatar  *string `json:"avatar"`
			Display *string `json:"display"`
			Gender  *string `json:"gender"`
			Role    *string `json:"role"`
			Human   string  `json:"human"` // from the human's own terminal, as crew person tells: it refuses in an agent's shell
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// A local tool may be an agent: it cannot dress up as the human, nor give
		// itself a role, which rights go by; the mod sets one as an agent starts.
		// The human's own terminal sets a role as the page does.
		if !fromUI(r) {
			if q.Name == s.Owner() {
				writeErr(w, http.StatusForbidden, errors.New("the human's own look changes on the page"))
				return
			}
			// A first role goes as the agent starts (the mod sets it), not once it is at work.
			if cur := fold.LoadPeople(d.Dir)[q.Name].Role; q.Human == "" && q.Role != nil && cur != *q.Role && (cur != "" || s.Wrote(q.Name)) {
				writeErr(w, http.StatusForbidden, fmt.Errorf("%s's role changes on the page", q.Name))
				return
			}
		}
		if q.Display != nil && q.Name != s.Owner() && strings.EqualFold(strings.TrimSpace(*q.Display), s.Owner()) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%q is the human's name", *q.Display))
			return
		}
		m, err := fold.SetPerson(d.Dir, q.Name, q.Avatar, q.Display, q.Gender, q.Role)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, m)
	})
	// The human removes an agent: out of every room and out of Crew, its name and look gone; not one at work.
	// The human removes an agent — on the page, in a terminal of theirs — or the orchestrator does, its session
	// telling: no other agent removes one.
	mux.HandleFunc("POST /api/drop", takes(func(r *http.Request, q struct {
		Name    string
		Session int
	}) (any, error) {
		if !fromUI(r) && q.Session > 1 && !s.Orchestrates(q.Session) {
			return nil, status{http.StatusForbidden, fmt.Errorf("an agent is removed by the human or by %s", store.Orchestrator)}
		}
		return d.dropAgent(q.Name)
	}))
	// The flow the Crew plugins bring: the track's steps and words, the pipeline rooms.
	mux.HandleFunc("GET /api/flow", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, flow.Load(flow.Config()))
	})
	// Rights: anyone reads them; only the page changes them, so an agent cannot widen its own.
	mux.HandleFunc("GET /api/rights", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, fold.LoadRights(d.Dir))
	})
	mux.HandleFunc("POST /api/rights", takes(func(r *http.Request, q fold.Rights) (any, error) {
		if !fromUI(r) {
			return nil, status{http.StatusForbidden, errors.New("rights are set on the page, by the human")}
		}
		if err := s.SaveRights(q); err != nil {
			return nil, err
		}
		return fold.LoadRights(d.Dir), nil
	}))
	// What the Crew plugins' commands reach outside: whether the tokens are there, never the tokens.
	mux.HandleFunc("GET /api/connections", func(w http.ResponseWriter, r *http.Request) {
		type conn struct {
			Name  string `json:"name"`
			Ready bool   `json:"ready"`
			Files string `json:"files"` // where its tokens go
		}
		home, _ := os.UserHomeDir()
		out := []conn{}
		for _, c := range flow.Load(flow.Config()).Connect {
			var files []string
			for _, s := range c.Secrets {
				if s.File != "" {
					files = append(files, "~/"+s.File)
				}
			}
			out = append(out, conn{c.Name, c.Ready(home), strings.Join(files, ", ")})
		}
		writeJSON(w, out)
	})
	// The MCP servers of the orchestrator's session, whose agents have their tools: how each stands, from its transcript.
	mux.HandleFunc("GET /api/mcp", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, agent.McpServers(d.busy.PathOf("orchestrator")))
	})
	// What the plugins' settings hold, by setting: the page sets them and sees no secret; the socket reads them whole.
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{}
		for _, p := range flow.Load(flow.Config()).Plugins {
			for _, st := range p.Settings {
				m := agent.LoadSetting(d.Dir, st.Key)
				if out[st.Key] = m; fromUI(r) {
					out[st.Key] = agent.Seen(st, m)
				}
			}
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("POST /api/settings", takes(func(r *http.Request, q struct {
		Key    string             `json:"key"`
		Name   string             `json:"name"`
		Fields map[string]*string `json:"fields"`
	}) (any, error) {
		st, ok := flow.Load(flow.Config()).Setting(q.Key)
		if !ok {
			return nil, errors.New("no plugin has the setting " + q.Key)
		}
		m, err := agent.SetRecord(d.Dir, st, q.Name, q.Fields)
		if err != nil {
			return nil, err
		}
		return agent.Seen(st, m), nil
	}))
	// What subagents under Crew names run on, the plugins' role files' starts filled in; own: what the human set
	// on the page, which a reset takes off.
	type starts struct {
		agent.Prefs
		Own agent.Prefs `json:"own"`
	}
	withStarts := func(p agent.Prefs) starts {
		return starts{agent.WithStarts(p, append(flow.Load(flow.Config()).Plugins, flow.OwnStart(flow.Config())), agent.LoadHarness(d.Dir)), p}
	}
	mux.HandleFunc("GET /api/agents", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, withStarts(agent.LoadPrefs(d.Dir)))
	})
	mux.HandleFunc("POST /api/agents", takes(func(r *http.Request, q agent.Prefs) (any, error) {
		was := withStarts(agent.LoadPrefs(d.Dir))
		p, err := agent.SavePrefs(d.Dir, q)
		if err == nil {
			restartsSaid(s, agent.Restarts(was.Prefs, withStarts(p).Prefs))
		}
		return withStarts(p), err
	}))
	// What the orchestrator's harness offers its agents: its mod tells as its session enters Crew, the page reads it.
	mux.HandleFunc("GET /api/harness", func(w http.ResponseWriter, r *http.Request) {
		// With what each model name resolves to now, as agents' own records say: the page names the version.
		resolved, seen := agent.Models()
		writeJSON(w, struct {
			agent.Harness
			Resolved map[string]string `json:"resolved,omitempty"`
			Seen     []string          `json:"seen,omitempty"` // full ids in use of late: one newer than its name gives is offered too
		}{agent.LoadHarness(d.Dir), resolved, seen})
	})
	mux.HandleFunc("POST /api/harness", local("a session's mod reports it", takes(func(r *http.Request, q agent.Harness) (any, error) {
		return agent.SaveHarness(d.Dir, q)
	})))
	// Who works right now, for the page; a session's mod reports its agents.
	mux.HandleFunc("GET /api/busy", func(w http.ResponseWriter, r *http.Request) {
		if fromUI(r) { // a page asks only while in sight: the human is looking
			d.push.look()
		}
		d.busy.ReadTranscripts()
		writeJSON(w, map[string]any{"busy": d.busy.List(), "ctx": d.busy.Contexts(), "doing": d.busy.Doings(), "seen": d.busy.SeenBy(), "asking": d.busy.Asking(),
			"listening": s.Listeners()}) // a share link gets no doing: commands stay on this device; listening: whether an orchestrator is on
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
			Session int    // the joining session's process: a name another session listens for is refused
			Config  string // its harness's config folder when not the default one (CLAUDE_CONFIG_DIR)
		}
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if q.Session != 0 && s.HeldElsewhere(q.Name, q.Session) {
			writeErr(w, http.StatusConflict, fmt.Errorf("%s is taken by another session on this device: this session is not %s; do not join it, carry on without that name", q.Name, q.Name))
			return
		}
		// For now a session joins only as the orchestrator; the names of its
		// agents it joins itself. A join that tells no session (a terminal's
		// crew join) is the human's.
		if q.Session > 1 && q.Name != store.Orchestrator && !s.Orchestrates(q.Session) {
			writeErr(w, http.StatusForbidden, fmt.Errorf("%s: for now a session joins Crew only as %s, and the orchestrator joins the names of the agents it starts; do not join, carry on without Crew", q.Name, store.Orchestrator))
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
		if q.Name == store.Orchestrator && q.Session > 1 {
			s.Orchestrate(q.Session, q.Config)
		}
		p, err := agent.Christen(d.Dir, q.Name)
		if err != nil {
			log.Printf("%s: %v", q.Name, err) // a face drawn without it is no reason to refuse the join
		}
		writeJSON(w, map[string]any{"name": q.Name, "pub": pub, "pos": s.Resume(q.Name), "gender": p.Gender, "display": p.Display})
	}))
	// A session leaves Crew: the names it joined stop listening here.
	mux.HandleFunc("POST /api/unlisten", local("agents leave over the local socket", takes(func(r *http.Request, q struct{ Names []string }) (any, error) {
		for _, n := range q.Names {
			if err := s.Unlisten(n); err != nil {
				return nil, err
			}
		}
		return map[string]bool{"ok": true}, nil
	})))
	// A name for an agent about to join, the handle spelled from it.
	mux.HandleFunc("POST /api/name", local("agents are named over the local socket", func(w http.ResponseWriter, r *http.Request) {
		// An idle agent first, for Crew's own agent alone (a plugin's role is set as its agent starts, which a
		// name that has written refuses): one of this device not at work, not asking, not in Crew, in no room
		// not put away, no loop still reporting to it, not the orchestrator. What came for it before is not
		// replayed to the new task. Else a new name.
		var q struct{ Role string }
		readJSON(r, &q)
		listening, busy, asking, rooms, loops := s.Listeners(), d.busy.List(), d.busy.Asking(), s.Rooms(), d.loops.List()
		open := map[string]bool{}
		for _, r := range rooms {
			open[r.Name] = !r.Archived
		}
		idle := func(n string) bool {
			_, on := busy[n]
			_, asks := asking[n]
			return n != store.Orchestrator && s.LocalAgent(n) && !on && !asks && !slices.Contains(listening, n) &&
				!slices.ContainsFunc(s.Joined(n), func(r string) bool { return open[r] }) &&
				!slices.ContainsFunc(loops, func(lp loop.Loop) bool { return slices.Contains(lp.To, n) })
		}
		if q.Role == "" || q.Role == "default" {
			if h, p := agent.Reuse(d.Dir, idle); h != "" {
				s.Forget(h)
				writeJSON(w, map[string]string{"name": h, "display": p.Display, "gender": p.Gender})
				return
			}
		}
		h, p, err := agent.NewAgent(d.Dir, s.Known)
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
		if busy := (*fold.BusyError)(nil); errors.As(err, &busy) {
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
		if s.Left(f.For) { // a watch its session left behind ends with it, not on the next reconnect
			writeErr(w, http.StatusGone, fmt.Errorf("%s left Crew on this device: join again to get its events", f.For))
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

// scheme: root's, built at most every ten seconds.
func (d *Daemon) scheme(root, home string) scheme.Scheme {
	d.schemeMu.Lock()
	defer d.schemeMu.Unlock()
	if d.schemeRoot == root && time.Since(d.schemeAt) < 10*time.Second {
		return d.schemeOut
	}
	s := d.Store
	l := scheme.Live{Dir: d.Dir, Roles: map[string]string{}, Known: s.Known, States: d.peers.States(), UIAddr: d.uiAddr}
	for n, p := range fold.LoadPeople(d.Dir) {
		if p.Role != "" {
			l.Roles[n] = p.Role
		}
	}
	for _, ri := range s.Rooms() {
		if ri.Archived || ri.Responsible == "" {
			continue
		}
		if ri.Step == "" {
			continue
		}
		m := []string{ri.Responsible}
		if st, err := s.RoomState(ri.Name, 1); err == nil {
			for _, mv := range st.Members {
				m = append(m, mv.Name)
			}
		}
		l.Pipeline = append(l.Pipeline, m)
	}
	l.Peers, _ = peer.LoadConfig(d.Dir)
	d.schemeRoot, d.schemeAt, d.schemeOut = root, time.Now(), scheme.Build(root, home, l)
	return d.schemeOut
}

// withNow adds to a room's tasks where what their loops watch stands, as
// each loop's watcher keeps it (loop.NowPath): every run of a loop is a task,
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

// setUpPipeline makes the pipeline rooms the Crew plugins bring, as the
// human: a room whose card has no step yet gets its step, topic, how and
// responsible; one set up already is left as it is.
func setUpPipeline(st *store.Store, f flow.Flow) {
	for _, p := range f.Pipeline {
		if p.Room == "" || p.Step == "" || st.Card(p.Room, "step") != "" {
			continue
		}
		fields := map[string]string{"step": p.Step}
		for k, v := range map[string]string{"topic": p.Topic, "how": p.How, "responsible": p.Responsible} {
			if v != "" {
				fields[k] = v
			}
		}
		body, _ := json.Marshal(fold.CardBody{Fields: fields})
		if _, err := st.Post(store.PostReq{Room: p.Room, Kind: "card", Body: body}); err != nil {
			log.Printf("pipeline %s: %v", p.Room, err)
		}
	}
}

// restartsSaid tells the orchestrator, in the room it answers for, that agents of some roles start otherwise now:
// a running agent keeps what it started with, so it restarts them between their steps. Nothing changed, or no
// room of the orchestrator's: nothing said.
func restartsSaid(s *store.Store, changed []string) {
	if len(changed) == 0 {
		return
	}
	var at string
	for _, r := range s.Rooms() {
		if r.Responsible == "orchestrator" && !r.Archived && (at == "" || r.Pipeline != "") {
			at = r.Name
		}
	}
	if at == "" {
		return
	}
	text := "@orchestrator агенты стартуют иначе:\n- " + strings.Join(changed, "\n- ") + "\nЗапущенные держат прежнее. Перезапусти агентов этих ролей между их шагами: останови и запусти снова с журналом."
	body, _ := json.Marshal(fold.MsgBody{Text: text, To: []string{"orchestrator"}})
	if _, err := s.Post(store.PostReq{Room: at, Kind: "msg", Body: body}); err != nil {
		log.Printf("crew: telling the orchestrator of new agent starts: %v", err)
	}
}

// dropAgent: an agent out of every room and out of Crew, its name and look gone; not one at work.
func (d *Daemon) dropAgent(name string) (map[string]fold.Person, error) {
	if _, on := d.busy.List()[name]; on {
		return nil, status{http.StatusConflict, fmt.Errorf("%s is at work: remove it once it is done", name)}
	}
	if err := d.Store.Drop(name); err != nil {
		return nil, err
	}
	empty := ""
	return fold.SetPerson(d.Dir, name, &empty, &empty, &empty, &empty)
}

// staleAge, sweepHour: each night past sweepHour, local time, the daemon removes the agents idle for staleAge
// (Store.Stale), as the human would on the page; a Mac asleep then sweeps as it wakes.
const (
	staleAge  = 72 * time.Hour
	sweepHour = 4
)

func (d *Daemon) sweepNightly(ctx context.Context) {
	var done string // the day swept
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if day := now.Format(time.DateOnly); now.Hour() >= sweepHour && day != done {
				done = day
				for _, n := range d.Store.Stale(staleAge) {
					if _, err := d.dropAgent(n); err != nil {
						log.Printf("sweep: %s: %v", n, err)
					} else {
						log.Printf("sweep: %s removed, idle for %v", n, staleAge)
					}
				}
			}
		}
	}
}
