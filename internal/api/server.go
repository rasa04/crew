// Package api is the daemon: it serves one store to local tools over a unix
// socket and to the page over HTTP, runs this device's loops, syncs with its
// peers, serves read-only links and invites, and pushes notifications.
package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/rasa04/crew/internal/flow"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/loop"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/scheme"
	"github.com/rasa04/crew/internal/store"
)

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
	uiOff    string // why the page is off, "" when it is on
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
	replaced chan struct{} // closed once the folder is another than the one read at the start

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
	heard struct { // the sessions that hold prompts, and when each was last seen listening
		sync.Mutex
		at map[string]time.Time
	}
	spent  agent.Spend
	lines  roomLines
	reads  readings
	posted posted
	push   *pusher
	auth   *auth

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
	// One that is there and cannot be read (another user's, held by another program on Windows) is not an empty one: Crew
	// would go on with no loops, no password, no devices, every name's events lost, and save that over it.
	for _, n := range []string{"peers.json", "dropped.json", "waits.json", "orchestrator.json", "loops.json", "auth.json", "push.json", "shares.json"} {
		if f, err := os.Open(filepath.Join(dir, n)); err == nil {
			f.Close()
		} else if !errors.Is(err, os.ErrNotExist) {
			lock.Close()
			return nil, err
		}
	}
	var trust store.Trust
	if cfg, err := peer.LoadConfig(dir); err != nil {
		log.Printf("peers.json: %v", err)
	} else {
		trust = cfg.Trust()
	}
	fl := flow.Installed()
	st, err := store.Open(dir, trust)
	if err != nil {
		lock.Close()
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, "peers.json")); errors.Is(err, os.ErrNotExist) && st.Strangers() > 0 {
		platform.Alarm("peers.json is gone from %s, and with it the human's other devices: what was said on them stands under keys instead of names, and nothing goes between them. crew peer listen ADDR and crew peer invite on one, crew peer join CODE on the other bring them back", dir)
	}
	var track, fields []string // a task's way and its card's fields are the plugins' to name
	for _, s := range fl.Track {
		track = append(track, s.Step)
	}
	for _, c := range fl.Card {
		fields = append(fields, c.Field)
	}
	st.SetFlow(track, fields)
	d := &Daemon{Store: st, Dir: dir, lock: lock, sock: filepath.Join(dir, "crew.sock"), done: make(chan struct{}), replaced: make(chan struct{}), peers: peer.New(st, dir)}
	d.busy.Load(filepath.Join(dir, "busy.json"))
	d.spent.Keep(filepath.Join(dir, "spent.gob"))
	os.Remove(d.sock) // stale after a crash; the flock says nobody else owns it
	ln, err := net.Listen("unix", d.sock)
	if err != nil {
		lock.Close()
		if len(d.sock) > 100 {
			err = fmt.Errorf("%w: a unix socket's path fits about 100 bytes, this one is %d; set CREW_HOME to a shorter folder", err, len(d.sock))
		}
		return nil, err
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false) // Close removes it: in a folder put back it may be the next daemon's by then
	os.Chmod(d.sock, 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	if d.loops, err = loop.Open(ctx, st, dir); err != nil {
		platform.Alarm("loops: %v", err)
	}
	go st.KeepWaits(ctx, 10*time.Second)
	go d.sweepNightly(ctx)
	go d.watchFolder(ctx)
	setUpPipeline(st, fl)
	d.push = newPusher(dir, st)
	d.push.look() // a page open through the restart asks again in seconds
	go d.push.watch(ctx)
	d.auth = loadAuth(dir)
	d.auth.ended = d.push.sessionEnded
	mux := d.routes()
	d.api = hearsStop(&http.Server{Handler: sayPanic(mux), ReadHeaderTimeout: 5 * time.Second})

	if tl, err := net.Listen("tcp", UIAddr()); err != nil {
		log.Printf("ui: %v; the web page is off, tools still work", err)
		d.uiOff = err.Error()
	} else {
		token, err := uiToken(dir)
		if err != nil {
			tl.Close()
			ln.Close()
			d.Close()
			return nil, err
		}
		d.uiAddr = tl.Addr().String()
		d.ui = hearsStop(&http.Server{Handler: gzipped(guard(sayPanic(mux), token, d.uiAddr, d.auth)), ReadHeaderTimeout: 5 * time.Second})
		go d.ui.Serve(tl)
	}
	if err := d.peers.Start(ctx); err != nil {
		log.Printf("peers: %v", err)
	}
	if err := d.loadShares(); err != nil {
		log.Printf("shares: %v", err)
	}
	alarmsSaid(st)
	go d.api.Serve(ln) // once all it reads is set: a command that started the daemon asks at once
	if d.uiOff == "" {
		log.Printf("crew: serving %s, ui http://%s", dir, onLoopback(d.uiAddr))
	} else {
		log.Printf("crew: serving %s", dir)
	}
	return d, nil
}

// sayPanic: a request that fell on a bug is answered so, and the orchestrator hears of it. net/http cuts the connection
// and tells the log alone: to the caller it reads as a daemon gone.
func sayPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			e := recover()
			if e == nil {
				return
			}
			if e == http.ErrAbortHandler {
				panic(e)
			}
			platform.Alarm("a bug in Crew: %s fell: %v; the trace is in crew.log", r.Pattern, e) // not the path: a link's has its token
			log.Printf("%s: %v\n%s", r.Pattern, e, debug.Stack())
			writeErr(w, http.StatusInternalServerError, fmt.Errorf("a bug in Crew, part of this may be done: %v", e))
		}()
		next.ServeHTTP(w, r)
	})
}

// hearsStop: a server's waits and streams end as it shuts down; by themselves they end in 50 s, or never.
func hearsStop(s *http.Server) *http.Server {
	ctx, cancel := context.WithCancel(context.Background())
	s.BaseContext = func(net.Listener) context.Context { return ctx }
	s.RegisterOnShutdown(cancel)
	return s
}

// answerAll stops the servers. What was asked is answered first: a write cut off is written, and its writer, told it
// failed, writes it again. A second is many writes' time, and a connection opened and not used yet holds Shutdown for all of it.
func (d *Daemon) answerAll() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, s := range []*http.Server{d.api, d.ui} {
		if s != nil {
			s.Shutdown(ctx)
			s.Close()
		}
	}
}

func (d *Daemon) Close() {
	if d.cancel != nil {
		d.cancel()
	}
	if d.loops != nil {
		// launchd kills the daemon 5 s after the SIGTERM of `kickstart -k`: the runs' 3 s, the second a cut run may
		// take to go and the servers' second below fit in it. A run cut does not count: its loop is due again as the next daemon starts.
		d.loops.Wait(3 * time.Second)
	}
	d.peers.Close()
	d.shareMu.Lock()
	if d.shareSrv != nil {
		d.shareSrv.Close()
	}
	d.shareMu.Unlock()
	d.answerAll()
	if err := d.Store.SaveWaits(); err != nil {
		log.Printf("waits: %v", err)
	}
	if err := d.busy.Save(filepath.Join(d.Dir, "busy.json")); err != nil {
		log.Printf("busy: %v", err)
	}
	if err := d.spent.Save(); err != nil {
		log.Printf("spent: %v", err)
	}
	os.Remove(d.sock)
	d.Store.Close()
	d.lock.Close()
}

// watchFolder: whether ~/.crew was moved away or a copy put back over it while the daemon runs. It would go on as if
// nothing happened, and write what it remembers among the copy's files.
func (d *Daemon) watchFolder(ctx context.Context) {
	lock, err := d.lock.Stat()
	key := filepath.Join(d.Dir, "keys", d.Store.Owner()+".json") // written once, as it is made
	was, kerr := os.Stat(key)
	moved := func() bool {
		if runtime.GOOS == "windows" || err != nil || kerr != nil { // Windows lets no one move a folder with an open file
			return false
		}
		if now, err := os.Stat(filepath.Join(d.Dir, "lock")); errors.Is(err, os.ErrNotExist) || err == nil && !os.SameFile(lock, now) {
			return true
		}
		now, err := os.Stat(key)
		return err == nil && !(os.SameFile(was, now) && was.ModTime().Equal(now.ModTime()))
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for !moved() {
		select {
		case <-ctx.Done():
			return
		case <-d.Store.Replaced():
			close(d.replaced)
			return
		case <-t.C:
		}
	}
	close(d.replaced)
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

// crashRe: how the Go runtime begins what it says of a process it ends.
var crashRe = regexp.MustCompile(`(?m)^(panic|fatal error|SIG[A-Z]+): .*$`)

// crashed: what the daemon before this one fell of, by the log it left; "" when it was stopped, or killed with no word.
func crashed(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	f.Seek(-1<<20, io.SeekEnd) // a shorter one is read from its start
	b, _ := io.ReadAll(f)
	return string(crashRe.Find(b[max(0, bytes.LastIndex(b, []byte("crew: serving "))):]))
}

func Serve(dir string) error {
	if why := crashed(filepath.Join(dir, "crew.log")); why != "" { // it is back in a second, and nobody would know
		platform.Alarm("Crew fell and is started again; the trace is in %s: %s", filepath.Join(dir, "crew.log"), why)
	}
	debug.SetGCPercent(50) // the store sits in memory whole, and the default lets garbage grow to its size again
	trimLog(filepath.Join(dir, "crew.log"))
	log.SetOutput(&platform.Quiet{W: os.Stderr})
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
	case <-d.replaced: // no Close: it would save what is remembered here into the folder put back
		d.answerAll() // the call that found it out hears that its words were not written
		return fmt.Errorf("%s was moved or replaced while Crew ran; the next start reads what is there now", dir)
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
			platform.Alarm("pipeline room %s is not set up: %v", p.Room, err)
		}
	}
}

// sweepHour: each night past it, local time, the daemon removes the agents idle for store.StaleAge (Store.Stale), as
// the human would on the page; a Mac asleep then sweeps as it wakes.
const sweepHour = 4

func (d *Daemon) sweepNightly(ctx context.Context) {
	var done string // the day swept
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			platform.Zone()
			now = now.Local()
			alarmsSaid(d.Store)
			if day := now.Format(time.DateOnly); now.Hour() >= sweepHour && day != done {
				done = day
				trimLog(filepath.Join(d.Dir, "crew.log")) // a daemon that runs for months never comes by Serve's
				for _, n := range d.Store.Stale(store.StaleAge) {
					if _, err := d.dropAgent(n); err != nil {
						log.Printf("sweep: %s: %v", n, err)
					} else {
						log.Printf("sweep: %s removed, idle for %v", n, store.StaleAge)
					}
				}
			}
		}
	}
}
