// Package loop runs loops: a command the daemon runs on a schedule as a
// participant of a room. A loop speaks only when its command's output
// changes, and stops by itself when the output matches its until pattern or
// its time is up. Output that starts with "~ " is news for the room, not for
// anyone to act on: it is posted without waking the recipients. A message to
// the loop runs it at once; "stop" from its human or their agents stops it.
// Loops live on the device that started them; their room shows them as a
// task.
//
// A loop's command may watch something: it keeps what it saw where the loop
// says (CREW_STATE), and a loop whose command does says a line again when it
// comes again (Watches); the page shows where things stand (CREW_NOW) and what
// it asks when (CREW_CHECKS); a host it cannot reach, said as its last error
// (OfflineRe), holds the loop without a word. A Crew plugin's commands are such.
package loop

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

const (
	minEvery   = 10 * time.Second
	defaultMax = 24 * time.Hour
	runTimeout = 10 * time.Minute // a run's, unless its loop says otherwise
	maxTimeout = 2 * time.Hour    // a loop that runs an agent; a hung run must not hold its loop for a day
	maxOutput  = 4000
	apart      = 250 * time.Millisecond // loops overdue at the daemon's start: not all at the hosts they ask in one second
)

type Loop struct {
	Name  string        `json:"name"`
	Room  string        `json:"room"`
	To    []string      `json:"to"`
	Cmd   []string      `json:"cmd"`
	Dir   string        `json:"dir,omitempty"`
	Every time.Duration `json:"every"`
	Until string        `json:"until,omitempty"`
	Max   time.Duration `json:"max,omitempty"` // in a start request; Ends after that
	// Slowest holds the backoff: a watch on what people change by hand
	// (a ticket's status) looks at least this often.
	Slowest time.Duration `json:"slowest,omitempty"`
	Timeout time.Duration `json:"timeout,omitempty"` // how long one run may take
	Ends    int64         `json:"ends,omitempty"`
	Task    string        `json:"task,omitempty"`
	Last    string        `json:"last,omitempty"`
	Err     string        `json:"err,omitempty"`    // the error said since Last, if any
	ErrAt   int64         `json:"err_at,omitempty"` // failing since, unix ms
	Ran     int64         `json:"ran,omitempty"`    // unix ms; its minus while a run a restart cut is owed: due at once, and what was said since is heard
	Idle    int           `json:"idle,omitempty"`   // runs in a row that changed nothing
	// Unsaid: its word the room did not take (a full disk), as a command prints it, "~ " when it wakes nobody.
	Unsaid string `json:"unsaid,omitempty"`
	// Offline: the host it holds for, unreachable now: in a listing, never
	// kept. Its next run is when the host answers, not at its pace.
	Offline string `json:"offline,omitempty"`
	// Pid, PidAt (unix ms): its run under way, for the daemon after one that
	// died: the command outlives it. In the file only.
	Pid   int   `json:"pid,omitempty"`
	PidAt int64 `json:"pid_at,omitempty"`
}

// backoff: a loop whose report stays the same runs less often: three runs at
// its own pace, five at 5 minutes, ten at 10, then hourly. A change brings the
// pace back.
func backoff(every time.Duration, idle int) time.Duration {
	step := every
	switch {
	case idle >= 18:
		step = time.Hour
	case idle >= 8:
		step = 10 * time.Minute
	case idle >= 3:
		step = 5 * time.Minute
	}
	return max(every, step)
}

// Pace: how long until the loop's next run.
func (lp Loop) Pace() time.Duration {
	d := backoff(lp.Every, lp.Idle)
	if lp.Slowest > 0 && d > lp.Slowest {
		d = max(lp.Slowest, lp.Every)
	}
	return d
}

// due: how long until its next run, or its end.
func (lp Loop) due() time.Duration {
	return min(time.Until(time.UnixMilli(lp.Ran).Add(lp.Pace())), lp.Pace(), time.Until(time.UnixMilli(lp.Ends)))
}

// leftRunning: a daemon that died left the loop's run at work. Another process
// may have its number by now, but started at another time. Past its timeout,
// nobody cuts it: the loop waits no longer.
func (lp Loop) leftRunning() bool {
	began := time.UnixMilli(lp.PidAt)
	if lp.Pid == 0 || time.Since(began) > lp.Timeout {
		return false
	}
	at, ok := platform.StartedAt(lp.Pid)
	return ok && at.Sub(began).Abs() < 10*time.Second
}

type loopRun struct {
	Loop
	until   *regexp.Regexp
	stop    context.CancelCauseFunc
	gone    chan struct{} // closed once it no longer runs
	offline string        // the host its command last found unreachable; written under Loops.mu, List reads it
	refused string        // why the room did not take its word, while it does not; as offline
	answers string        // the host that came back, till its command runs well
	owed    bool          // a look asked for as the daemon went down, not taken by then
	began   int64         // when it was launched here, unix ms
	wait    time.Duration // till its first run here
}

type Loops struct {
	s    *store.Store
	dir  string
	path string
	ctx  context.Context // the daemon's: its end pauses loops until the next start
	mu   sync.Mutex
	m    map[string]*loopRun
	gate netGate

	errFor    time.Duration // how long a loop fails before the room hears it; under mu
	waitDelay time.Duration // how long a run's pipes may outlive it
	hold      time.Duration // how often one that waits for a host asks the gate: soon after the gate's own dial finds it
	nap       time.Duration // how often a waiting loop looks at the wall clock
	again     time.Duration // how soon a loops.json that was not written is tried again
	unsaved   bool          // it was not: under mu
	wall      func() time.Time
	running   sync.WaitGroup
	runs      context.Context // what runs goes on as the daemon stops, until Wait gives up on it and cuts it
	cut       context.CancelFunc
}

// OfflineRe: a command's last word that a host it asks does not answer: the VPN is off,
// or the network is. That is no error to tell: the loop holds until the host is back.
var OfflineRe = regexp.MustCompile(`нет связи с (\S+)$`)

// NowPath: where a loop's command keeps where things stand, in words for
// people (CREW_NOW); the page shows it for the loop.
func NowPath(dir, loop string) string { return filepath.Join(dir, "watch", loop+".now") }

// StatePath: where a loop's command keeps what it saw (CREW_STATE), to say
// next time only what changed; files beside it named <loop>.<part>.json are its too.
func StatePath(dir, loop string) string { return filepath.Join(dir, "watch", loop+".json") }

// ChecksPath: where a loop's command says what it asks and when
// (CREW_CHECKS): [{"url": …, "next": unix ms}], next 0 at the loop's own
// next run. With none, the loop asks its command.
func ChecksPath(dir, loop string) string { return filepath.Join(dir, "watch", loop+".checks.json") }

// Check: one thing a loop asks, and when it asks it next (unix ms).
type Check struct {
	URL  string `json:"url"`
	Next int64  `json:"next"`
}

// Checks: what a loop asks and when, as its command says, or its command.
func Checks(dir string, lp Loop) []Check {
	next := max(lp.Ran+lp.Pace().Milliseconds(), time.Now().UnixMilli()) // overdue: it is running
	var out []Check
	if b, err := os.ReadFile(ChecksPath(dir, lp.Name)); err != nil || json.Unmarshal(b, &out) != nil || len(out) == 0 {
		return []Check{{strings.Join(lp.Cmd, " "), next}}
	}
	for i := range out {
		if out[i].Next < next {
			out[i].Next = next
		}
	}
	return out
}

// Watches tells a loop whose command watches: it says only what changed,
// so the same line twice is news twice: one keeps what it saw (CREW_STATE),
// or where things stand (CREW_NOW).
func Watches(dir, loop string) bool {
	_, err := os.Stat(filepath.Join(dir, "watch", loop+".json"))
	_, now := os.Stat(NowPath(dir, loop))
	return err == nil || now == nil
}

// netGate keeps the hosts the loops found unreachable. While one is, a dial a
// minute asks for every loop that waits on it, not each loop its own command.
type netGate struct {
	mu   sync.Mutex
	down map[string]time.Time // host → when it last did not answer
}

func (g *netGate) lost(host string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.down == nil {
		g.down = map[string]time.Time{}
	}
	g.down[host] = time.Now()
}

// up: whether host answers. Loops that ask meanwhile wait for the one dial
// and take its answer.
func (g *netGate) up(host string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	at, ok := g.down[host]
	if !ok {
		return true
	}
	if time.Since(at) < time.Minute {
		return false
	}
	if !answers(host) {
		g.down[host] = time.Now()
		return false
	}
	delete(g.down, host)
	return true
}

// answers: host takes a connection, at 443 when it names no port.
func answers(host string) bool {
	addr := host
	if _, _, err := net.SplitHostPort(host); err != nil {
		addr = net.JoinHostPort(host, "443")
	}
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func Open(ctx context.Context, s *store.Store, dir string) (*Loops, error) {
	l := &Loops{s: s, dir: dir, path: filepath.Join(dir, "loops.json"), ctx: ctx, m: map[string]*loopRun{}, errFor: 30 * time.Minute, waitDelay: 5 * time.Second,
		hold: 15 * time.Second, nap: time.Minute, again: 5 * time.Second, wall: func() time.Time { return time.Now().Round(0) }} // no monotonic reading
	l.runs, l.cut = context.WithCancel(context.Background())
	if err := os.MkdirAll(filepath.Join(dir, "watch"), 0o700); err != nil { // a command writes CREW_STATE there with no word on the folder
		log.Printf("loops: %v", err)
	}
	b, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	var saved []Loop
	if err := json.Unmarshal(b, &saved); err != nil {
		os.Rename(l.path, l.path+".bad") // the next save would write over it
		return l, fmt.Errorf("%s (kept as .bad): %w", l.path, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	late := time.Duration(0) // for the next overdue one
	for _, lp := range saved {
		lp.Every = max(lp.Every, minEvery) // a hand-edited file must not spin a loop
		if lp.Timeout <= 0 {               // saved before loops had their own
			lp.Timeout = runTimeout
		}
		re, err := compileUntil(lp.Until)
		if err == nil && len(lp.Cmd) == 0 { // run, it would take the daemon down at every start
			err = errors.New("a loop needs a command")
		}
		if err != nil {
			platform.Alarm("loop %s is dropped: %v", lp.Name, err)
			continue
		}
		if _, err := s.JoinLoop(lp.Name); err != nil { // its key was cut short by a crash, or is not in the copy put back: with none it is mute
			log.Printf("loop %s: %v", lp.Name, err)
		}
		if lp.Pid != 0 && lp.Unsaid == "" { // a daemon killed as its run ended: the room may have a report not kept here as said yet
			lp.Last = cmp.Or(s.LastSaid(lp.Room, lp.Name, report), lp.Last)
		}
		// A daemon started again keeps the loop's pace: what is not due yet waits
		// its turn, what is overdue runs now, one after another.
		lr := &loopRun{Loop: lp, until: re, owed: lp.Ran <= 0, wait: lp.due()}
		if lr.wait <= 0 {
			lr.wait, late = late, late+apart
		}
		l.launch(lr)
	}
	return l, nil
}

func compileUntil(s string) (*regexp.Regexp, error) {
	if s == "" {
		return nil, nil // an empty pattern would match the first run
	}
	re, err := regexp.Compile(s)
	if err != nil {
		return nil, fmt.Errorf("until: %w", err)
	}
	return re, nil
}

// Start validates a loop, shows it in its room and runs it right away.
func (l *Loops) Start(lp Loop) (Loop, error) {
	if len(lp.Cmd) == 0 {
		return lp, errors.New("a loop needs a command")
	}
	if st, err := l.s.RoomState(lp.Room, 0); err == nil { // named by its title, as people see it: what is said there comes under its name
		lp.Room = st.Name
	}
	if err := fold.CheckName(lp.Room); err != nil {
		return lp, err
	}
	if lp.Every < minEvery {
		return lp, fmt.Errorf("every is %s at least", minEvery)
	}
	if lp.Max <= 0 {
		lp.Max = defaultMax
	}
	if lp.Timeout < 0 || lp.Timeout > maxTimeout {
		return lp, fmt.Errorf("timeout is up to %s", maxTimeout)
	}
	if lp.Timeout == 0 {
		lp.Timeout = runTimeout
	}
	re, err := compileUntil(lp.Until)
	if err != nil {
		return lp, err
	}
	if len(lp.To) == 0 {
		lp.To = []string{l.s.Owner()}
	}
	if lp.To, err = l.s.CheckNames(lp.To); err != nil {
		return lp, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil {
		return lp, errStopping
	}
	if _, ok := l.m[lp.Name]; ok {
		return lp, fmt.Errorf("loop %s is running; crew loop stop %s first", lp.Name, lp.Name)
	}
	if _, err := l.s.JoinLoop(lp.Name); err != nil {
		return lp, err
	}
	v, err := l.post(lp, "task", fold.TaskBody{State: "working", Text: Describe(lp)})
	if err != nil {
		return lp, err
	}
	// A loop started again under its name picks up from what it said last:
	// the same report is not news. The rest of its state starts afresh,
	// whatever the request held.
	lp.Task, lp.Ends, lp.Max, lp.Last = v.ID, time.Now().Add(lp.Max).UnixMilli(), 0, l.s.LastSaid(lp.Room, lp.Name, report)
	lp.Err, lp.ErrAt, lp.Ran, lp.Idle, lp.Unsaid, lp.Offline, lp.Pid = "", 0, 0, 0, "", "", 0
	l.launch(&loopRun{Loop: lp, until: re})
	l.save()
	return lp, nil
}

// Repoint gives a running loop another command; the rest of it — its
// pace, what it said and saw, when it ends — stays, and nobody hears of it.
func (l *Loops) Repoint(name string, cmd []string, dir string) (Loop, error) {
	if len(cmd) == 0 {
		return Loop{}, errors.New("a loop needs a command")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	lr := l.m[name]
	if lr == nil {
		return Loop{}, fmt.Errorf("no loop %s here", name)
	}
	lr.Cmd, lr.Dir = cmd, dir
	l.save()
	return lr.Loop, nil
}

// Stop ends a loop: a run under way is cut, the end reported in its room, its
// name free for another start. What a run left behind may hold its pipes for
// waitDelay; Stop waits a little past that and no longer.
func (l *Loops) Stop(name, by string) error {
	l.mu.Lock()
	lr := l.m[name]
	l.mu.Unlock()
	if lr == nil {
		return fmt.Errorf("no loop %s here", name)
	}
	if l.ctx.Err() != nil { // too late to end it here: it would be back with the daemon
		return errStopping
	}
	lr.stop(errors.New("stopped by " + by))
	select {
	case <-lr.gone:
	case <-time.After(l.waitDelay + 5*time.Second):
	}
	return nil
}

var errStopping = errors.New("the daemon is stopping: say it again once it is back")

func (l *Loops) List() []Loop {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []Loop{}
	for _, lr := range l.m {
		lp := lr.Loop
		lp.Ran, lp.Offline, lp.Pid, lp.PidAt = max(lp.Ran, -lp.Ran), lr.offline, 0, 0
		if lr.refused != "" { // nobody hears it from the loop itself
			lp.Err = "Комната не берёт отчёт: " + lr.refused
		}
		out = append(out, lp)
	}
	return out
}

// launch registers and starts a loop; l.mu is held. A new one is the caller's
// to save: Open, which has them all from the file, must not write it short,
// the ones not launched yet left out.
func (l *Loops) launch(lr *loopRun) {
	ctx, stop := context.WithCancelCause(l.ctx)
	lr.stop, lr.gone, lr.began = stop, make(chan struct{}), time.Now().UnixMilli()
	l.m[lr.Name] = lr
	// Subscribed before it runs, so a message right after the start is heard;
	// so is one that came past its last run as the daemon went down. What comes
	// from here on is heard whatever its date: another device may bring late
	// what was said on it before that run.
	f := store.Filter{For: lr.Name, Room: lr.Room}
	missed, sb := l.s.Subscribe(f, l.s.Pos())
	if lr.Ran != 0 {
		f.Since = max(lr.Ran, -lr.Ran)
		past, gone := l.s.Subscribe(f, 0)
		l.s.Unsubscribe(gone)
		missed = append(missed, past...)
	}
	l.running.Go(func() { l.run(ctx, lr, sb, missed); close(lr.gone) })
}

// Wait gives the loops, their context done, up to d to end their runs: a
// report a run was making is kept, not cut by the daemon's exit. What runs
// longer is cut, and its report lost.
func (l *Loops) Wait(d time.Duration) {
	defer func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.unsaved {
			l.save()
		}
	}()
	done := make(chan struct{})
	go func() { l.running.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-time.After(d):
	}
	l.cut()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
}

func (l *Loops) run(ctx context.Context, lr *loopRun, sb *store.Sub, missed []store.View) {
	defer func() { l.s.Unsubscribe(sb); lr.stop(nil) }() // its ctx leaves the daemon's too
	asked := lr.owed                                     // someone wants a look now: a watcher asks what it otherwise asks less often
	var stopped error                                    // its human's or their agent's word
	hear := func(v store.View, ok bool) {
		switch {
		case !ok: // fell behind; whatever it missed only asked for a run
			_, sb = l.s.Subscribe(store.Filter{For: lr.Name, Room: lr.Room}, l.s.Pos())
			asked = true
		case v.Kind == "msg" && isStop(v) && l.s.Ours(v.From):
			stopped = errors.New("stopped by " + v.From)
			lr.stop(stopped) // a run under way is cut
		default:
			asked = true
		}
	}
	for _, v := range missed {
		hear(v, true)
	}
	wait := lr.wait
	if asked || stopped != nil || lr.Unsaid != "" {
		wait = 0
	}
	next := func() time.Duration {
		l.mu.Lock() // Repoint may write it meanwhile
		defer l.mu.Unlock()
		return lr.due()
	}
	say := func() bool {
		l.mu.Lock()
		lp := lr.Loop
		l.mu.Unlock()
		text, quiet := strings.CutPrefix(lp.Unsaid, "~ ")
		if quiet {
			lp.To = nil
		}
		_, err := l.post(lp, "msg", fold.MsgBody{Text: text, To: lp.To})
		l.mu.Lock()
		defer l.mu.Unlock()
		switch {
		case err == nil:
			lr.Unsaid, lr.refused = "", ""
		case err.Error() == lr.refused: // logged
			return false
		default:
			lr.refused = err.Error()
			log.Printf("loop %s: %v", lr.Name, err)
		}
		l.save()
		return err == nil
	}
	for {
		// A timer's clock stands still while the machine sleeps, the wall's goes
		// on: asked every nap, it tells what fell due meanwhile.
		due, wall := time.Now().Add(wait), l.wall().Add(wait)
		for woken := false; !woken; {
			t := time.NewTimer(min(wait, l.nap))
			select {
			case <-ctx.Done():
				woken = true
			case v, ok := <-sb.C:
				hear(v, ok)
				woken = true
			case <-t.C:
				wait = min(time.Until(due), wall.Sub(l.wall()))
				woken = wait <= 0
			}
			t.Stop()
		}
		for more := true; more; { // several asks are one look
			select {
			case v, ok := <-sb.C:
				hear(v, ok)
			default:
				more = false
			}
		}
		if cause := context.Cause(ctx); cause != nil && cause != context.Canceled { // not the daemon going down
			stopped = cause
		}
		if stopped != nil {
			l.finish(lr, "canceled", stopped.Error())
			return
		}
		if ctx.Err() != nil { // the daemon goes down: no run starts now
			if asked || lr.Ran == 0 { // the look is owed: the next start takes it at once
				l.mu.Lock()
				lr.Ran = -cmp.Or(max(lr.Ran, -lr.Ran), lr.began)
				l.save()
				l.mu.Unlock()
			}
			return
		}
		// What the room did not take is said before the command runs again: one
		// that keeps what it saw would not say it twice.
		if said := strings.TrimPrefix(lr.Unsaid, "~ "); said != "" {
			if !say() {
				if time.Since(time.UnixMilli(lr.Ends)) < 24*time.Hour {
					wait = l.hold
					continue
				}
			} else if report(said) && lr.until != nil && lr.until.MatchString(said) {
				l.finish(lr, "completed", FirstLine(said))
				return
			} else if wait = next(); wait > 0 && !asked {
				continue
			}
		}
		if time.Now().UnixMilli() >= lr.Ends {
			why := "time is up"
			if lr.Last != "" { // where things stand, so its recipients need not look
				why += "; last: " + FirstLine(lr.Last)
			}
			l.mu.Lock()
			lp := lr.Loop // Repoint may write it meanwhile
			l.mu.Unlock()
			if _, err := l.post(lp, "msg", fold.MsgBody{Text: "loop stopped: " + why, To: lp.To}); err != nil {
				log.Printf("loop %s: %v", lr.Name, err)
				if time.Since(time.UnixMilli(lr.Ends)) < 24*time.Hour { // a full disk passes: who waits on the loop has nothing else to hear it from
					wait = l.hold
					continue
				}
			}
			l.finish(lr, "canceled", why)
			return
		}
		if lr.leftRunning() {
			wait = 2 * time.Second // two at once would do its work twice
			continue
		}
		if lr.offline != "" {
			if !l.gate.up(lr.offline) {
				wait = l.hold // back, it runs at once
				continue
			}
			l.mu.Lock()
			lr.offline, lr.answers = "", lr.offline
			l.mu.Unlock()
		}
		l.mu.Lock()
		cur := lr.Loop // Repoint may change its command meanwhile
		l.mu.Unlock()
		// What is said meanwhile is heard at once: a stop cuts the run, a look
		// asked for comes right after it, once for all who asked.
		var out string
		var failed bool
		ended, by := make(chan struct{}), asked
		asked = false
		go func() { out, failed = l.exec(ctx, cur, by); close(ended) }()
		for on := true; on; {
			select {
			case <-ended:
				on = false
			case v, ok := <-sb.C:
				hear(v, ok)
			}
		}
		l.mu.Lock()
		lr.Pid, lr.PidAt = 0, 0 // saved with what comes of the run
		l.mu.Unlock()
		// Stopped, the run was cut and says nothing; the daemon going down let
		// it end, and its report is said (the watcher has kept what it saw),
		// unless Wait gave up on it.
		if ctx.Err() != nil && (context.Cause(ctx) != context.Canceled || l.runs.Err() != nil) {
			wait, asked = 0, asked || by // cut before it told: the look is owed still
			continue
		}
		// Nobody works here now: nothing to tell. But a host that is back, and
		// answers now, is no reason: held for it, the loop would run every
		// minute, broken, and never say so.
		if m := OfflineRe.FindStringSubmatch(out); failed && m != nil && (m[1] != lr.answers || !answers(m[1])) {
			asked = asked || by // the look asked for is taken once it is back
			l.gate.lost(m[1])
			l.mu.Lock()
			lr.offline = m[1]
			if lr.Err == "" { // one the room has heard stays, for it to hear that it is over
				lr.ErrAt = 0
			}
			l.save()
			l.mu.Unlock()
			wait = l.hold
			continue
		}
		var to []string                                // errors are for the room to see, not a reason to wake anyone
		out, quiet := strings.CutPrefix(out+" ", "~ ") // "~" alone too: nothing to say, said quietly
		out = strings.TrimSpace(out)
		said := "" // what the room hears
		l.mu.Lock()
		back := !failed && lr.Err != ""
		switch {
		case failed: // Last (CREW_LAST) stays the last report
			// A blip — a restart, a slow answer — is nobody's news: an error is
			// said once it has lasted, and once.
			if lr.ErrAt == 0 {
				lr.ErrAt = time.Now().UnixMilli()
			}
			if lr.Err == "" && time.Since(time.UnixMilli(lr.ErrAt)) >= l.errFor {
				lr.Err = "Не работает с " + time.UnixMilli(lr.ErrAt).Format("15:04") + ": " + strings.TrimPrefix(out, "crew: ")
				said = lr.Err
			}
		case out == "": // empty output says nothing and keeps the state
			if back {
				said = "Снова работает"
			}
		case out == lr.Last && !Watches(l.dir, lr.Name): // the same report: news only after an error, waking nobody
			if back {
				said = out
			}
		default:
			if !quiet {
				to = lr.To
			}
			lr.Last, said = out, out
		}
		if !failed {
			lr.Err, lr.ErrAt, lr.answers = "", 0, ""
		}
		if said != "" && !failed {
			lr.Idle = 0
		} else {
			lr.Idle++
		}
		lr.Ran = time.Now().UnixMilli()
		if said == "" {
			l.save()
		} else if lr.Unsaid = said; to == nil {
			lr.Unsaid = "~ " + said
		}
		l.mu.Unlock()
		// Said first, kept as said after: cut between the two, the daemon says
		// it once more, not never.
		if said != "" && !say() {
			wait = l.hold
			continue
		}
		if !failed && lr.until != nil && lr.until.MatchString(out) {
			l.finish(lr, "completed", FirstLine(out))
			return
		}
		wait = next() // a backoff pause ends with --max
		if asked {
			wait = 0
		}
	}
}

// exec runs the command once: its stdout, or the reason it failed.
func (l *Loops) exec(loop context.Context, lp Loop, asked bool) (string, bool) {
	ctx, cancel := context.WithTimeout(l.runs, lp.Timeout)
	defer cancel()
	defer context.AfterFunc(loop, func() {
		if context.Cause(loop) != context.Canceled { // stopped; the daemon going down leaves the run to wait
			cancel()
		}
	})()
	cmd := exec.CommandContext(ctx, lp.Cmd[0], lp.Cmd[1:]...)
	cmd.Dir = lp.Dir
	// Whoever started the daemon, crew in the command writes as the loop, never as the human.
	last := strings.ReplaceAll(lp.Last, "\x00", "") // no command starts with a NUL in its environment
	cmd.Env = append(os.Environ(), "CREW_LOOP="+lp.Name, "CREW_ROOM="+lp.Room, "CREW_LAST="+last, "CREW_AGENT=1", "CREW_AS="+lp.Name,
		"CREW_STATE="+StatePath(l.dir, lp.Name), "CREW_NOW="+NowPath(l.dir, lp.Name), "CREW_CHECKS="+ChecksPath(l.dir, lp.Name))
	if asked {
		cmd.Env = append(cmd.Env, "CREW_ASKED=1")
	}
	cmd.WaitDelay = l.waitDelay // a grandchild holding the pipes must not hang the loop
	platform.Child(cmd)
	out, errb := &capped{}, &capped{tail: true}
	cmd.Stdout, cmd.Stderr = out, errb
	err := cmd.Start()
	if err == nil {
		l.mu.Lock()
		if lr := l.m[lp.Name]; lr != nil {
			lr.Pid, lr.PidAt = cmd.Process.Pid, time.Now().UnixMilli()
			l.save()
		}
		l.mu.Unlock()
		err = cmd.Wait()
	}
	if errors.Is(err, exec.ErrWaitDelay) { // it exited 0; something it left behind holds the pipes
		// ponytail: what it left behind lives on, as under cron; kill the group
		// here (on Unix: a Windows pid may be someone else's by now) if they pile up.
		err = nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "ran longer than " + lp.Timeout.String(), true
	}
	if err != nil {
		for _, o := range []*capped{errb, out} { // a test run tells its failure on stdout, stderr empty: "exit status 1" says nothing
			said := strings.TrimSpace(o.String())
			if reason := strings.TrimSpace(said[strings.LastIndex(said, "\n")+1:]); reason != "" {
				return clip(reason), true
			}
		}
		return err.Error(), true
	}
	return clip(strings.TrimSpace(out.String())), false
}

func (l *Loops) finish(lr *loopRun, state, text string) {
	l.mu.Lock()
	lp := lr.Loop // Repoint may write it meanwhile
	l.mu.Unlock()
	if _, err := l.post(lp, "task", fold.TaskBody{Task: lp.Task, State: state, Text: text}); err != nil {
		log.Printf("loop %s: %v", lr.Name, err)
	}
	if err := l.s.Leave(lr.Room, lr.Name); err != nil { // done: off the room's list
		log.Printf("loop %s: %v", lr.Name, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, lr.Name)
	l.save()
}

func (l *Loops) post(lp Loop, kind string, body any) (store.View, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return store.View{}, err
	}
	return l.s.Post(store.PostReq{As: lp.Name, Room: lp.Room, Kind: kind, Body: b})
}

// save writes every loop down so they survive a daemon restart; l.mu is held.
func (l *Loops) save() {
	all := make([]Loop, 0, len(l.m))
	for _, lr := range l.m {
		all = append(all, lr.Loop)
	}
	b, err := json.MarshalIndent(all, "", "  ")
	if err == nil {
		err = platform.WriteFile(l.path, b) // synced before its rename: a power cut must not leave it empty, every loop gone
	}
	if err != nil {
		log.Printf("loops: %v", err)
	}
	// A disk that is full, or no descriptor left, passes: the next run may be hours off, and a restart before it
	// loses a loop just started, brings back one stopped and says a report twice.
	if err != nil && !l.unsaved {
		time.AfterFunc(l.again, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.unsaved && l.ctx.Err() == nil {
				l.unsaved = false
				l.save()
			}
		})
	}
	l.unsaved = err != nil
}

// report: a loop's message that tells what its command said, not what the
// loop says of itself (run, finish): that it stopped, fails, works again.
func report(text string) bool {
	return !strings.HasPrefix(text, "loop stopped: ") && !strings.HasPrefix(text, "Не работает с ") && text != "Снова работает"
}

func Describe(lp Loop) string {
	argv := append([]string{filepath.Base(lp.Cmd[0])}, lp.Cmd[1:]...)
	s := "↻ every " + lp.Every.String()
	if lp.Slowest > 0 {
		s += ", at least every " + lp.Slowest.String()
	}
	if lp.Timeout != runTimeout {
		s += ", a run up to " + lp.Timeout.String()
	}
	if lp.Until != "" {
		s += " until " + lp.Until
	}
	return s + ": " + strings.Join(argv, " ")
}

func isStop(v store.View) bool {
	var b fold.MsgBody
	if json.Unmarshal(v.Body, &b) != nil {
		return false
	}
	t := strings.ToLower(strings.TrimSpace(fold.MentionRe.ReplaceAllString(" "+b.Text, "")))
	return t == "stop" || t == "стоп"
}

// capped keeps the first maxOutput+1 bytes of a stream, or with tail the
// last maxOutput (where an error's reason is), so a chatty command cannot
// grow the daemon. Not a bytes.Buffer inside: io.Copy would use its
// ReadFrom and skip Write.
type capped struct {
	b    []byte
	tail bool
}

func (c *capped) Write(p []byte) (int, error) {
	switch {
	case c.tail:
		c.b = append(c.b, p...)
		if len(c.b) > maxOutput {
			c.b = append(c.b[:0], c.b[len(c.b)-maxOutput:]...)
		}
	case len(c.b) <= maxOutput:
		c.b = append(c.b, p[:min(len(p), maxOutput+1-len(c.b))]...)
	}
	return len(p), nil
}

// String: what was kept, its lines ended by LF whatever the command used (Windows tools end them CRLF).
func (c *capped) String() string { return strings.ReplaceAll(string(c.b), "\r\n", "\n") }

func FirstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// clip: what of a report is kept. A tool's own code page, or a rune the cut
// goes through, is one mark: loops.json and the room keep text, and a report
// they changed would be news again after a restart.
func clip(s string) string {
	cut := ""
	if len(s) > maxOutput {
		s, cut = s[:maxOutput], "…"
	}
	return strings.ToValidUTF8(s, "�") + cut
}
