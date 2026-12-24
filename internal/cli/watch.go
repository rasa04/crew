package cli

// Commands that listen: a watch prints a name's events, on runs a command for each.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// watchFor is crew watch: one name's events, or several names' in one process. Under CREW_ACKS=1 each line goes out
// after its position and a tab (0 for one with none, a notice), and an event counts as heard once its reader says so
// (crew heard), not as it is printed: a mod that dies with events on its hands gets them again.
func watchFor(c *client.Client, as string, fl map[string]string) error {
	platform.OnOrphan(func() { os.Exit(0) }) // not on: Codex starts it in the background of a shell that exits
	session, _ := strconv.Atoi(fl["session"])
	if session = cmp.Or(session, client.SessionPID(os.Getppid(), platform.ParentOf)); session > 1 { // 1: unknown (HeldElsewhere)
		// Its parent may be a shell that outlives the session (a pipe, a list of commands): the name stayed taken.
		platform.OnExit(session, func() {
			fmt.Fprintf(os.Stderr, "crew watch: session %d is gone\n", session)
			os.Exit(0)
		})
	}
	f := store.Filter{Room: fl["room"], Session: session, Acks: fl["room"] == "" && platform.Getenv("ACKS") != ""}
	line := func(v store.View) string {
		switch {
		case !f.Acks:
			return client.Line(v)
		case v.Kind == "notice":
			v.Pos = 0
		}
		return fmt.Sprintf("%d\t%s", v.Pos, client.Line(v))
	}
	say := func(line string) {
		if _, err := fmt.Println(line); err != nil { // a full disk under its output: not heard, it comes again to the next watch
			fmt.Fprintln(os.Stderr, "crew watch:", err)
			os.Exit(1)
		}
	}
	forWhom := cmp.Or(fl["for"], as) // --as or CREW_AS names whom, as for every other command
	names := list(forWhom)
	if len(names) < 2 {
		if len(names) == 1 {
			forWhom = names[0] // without the comma left after it
		}
		f.For = forWhom
		if err := watchCmd(c, f, func(v store.View) { say(line(v)) }); !left(err) {
			return err
		}
		return nil
	}
	// Several names in one process (a session's agents): each line goes
	// out after its name and a tab; a name refused says so on stderr, after
	// its name too, and the others go on.
	var mu sync.Mutex
	var wg sync.WaitGroup
	gone := 0
	for _, n := range names {
		wg.Go(func() {
			f := f
			f.For = n
			for {
				err := watchCmd(c, f, func(v store.View) {
					mu.Lock()
					defer mu.Unlock()
					say(n + "\t" + line(v))
				})
				mu.Lock()
				fmt.Fprintf(os.Stderr, "crew: %s: %v\n", n, err)
				if left(err) {
					gone++
				}
				mu.Unlock()
				if e := new(client.APIError); errors.As(err, &e) && e.Code < http.StatusInternalServerError {
					return
				}
				time.Sleep(time.Second) // the daemon was down as it asked: its watch over, this name alone would hear nothing
			}
		})
	}
	wg.Wait()
	if gone == len(names) {
		return nil
	}
	return errors.New("not listening for any of " + forWhom)
}

// left: the watch was refused as its name left Crew. It ends done, not
// failed, so whatever runs it does not start it again.
func left(err error) bool {
	var e *client.APIError
	return errors.As(err, &e) && e.Code == http.StatusGone
}

// heardCmd tells how far names' events were handled, by whoever reads their watch under CREW_ACKS=1.
func heardCmd(c *client.Client, pos []string) error {
	at := map[string]uint64{}
	for p := range slices.Chunk(pos, 2) {
		if len(p) < 2 {
			return errors.New("usage: crew heard NAME POS [NAME POS...]")
		}
		n, err := strconv.ParseUint(p[1], 10, 64)
		if err != nil {
			return fmt.Errorf("%q: an event's position, the number before its line", p[1])
		}
		at[p[0]] = max(at[p[0]], n)
	}
	return c.Post("/api/heard", at, nil)
}

// onCmd runs the command after "--" per event, {} replaced by the event's line.
func onCmd(c *client.Client, fl map[string]string, tail []string) error {
	if len(tail) == 0 || fl["for"] == "" {
		return errors.New("usage: crew on --for NAME [--room ROOM] [--pid PID] -- COMMAND ARGS ({} becomes the event line)")
	}
	if platform.BatchFile(tail[0]) && slices.ContainsFunc(tail, func(a string) bool { return strings.Contains(a, "{}") }) {
		return fmt.Errorf("%s is a batch file: cmd.exe would run an event's quote, & or %% as commands; give the program it starts (node with codex.js, a .exe)", tail[0])
	}
	if _, err := exec.LookPath(tail[0]); err != nil {
		return err
	}
	pid, _ := strconv.Atoi(fl["pid"])
	if pid > 0 {
		platform.OnExit(pid, func() { os.Exit(0) }) // the session it wakes is gone: so is the reason to wake it
	}
	// It listens for that session: the shell that put it in the background has exited, and its own parent tells of none.
	return watchCmd(c, store.Filter{For: fl["for"], Room: fl["room"], Session: pid}, func(v store.View) {
		line, argv := client.Line(v), make([]string, len(tail))
		for i, a := range tail {
			argv[i] = strings.ReplaceAll(a, "{}", line)
		}
		for try := 1; ; try++ {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // one hung run must not hold every next event
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			err := cmd.Run()
			if ctx.Err() != nil {
				err = errors.New("cut, still running after a minute")
			}
			cancel()
			missing := cmd.Process == nil && (errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist))
			switch {
			case err == nil:
				return
			case !missing && (cmd.Process != nil || try == 10): // it ran, and run again it might do its work twice
				fmt.Fprintf(os.Stderr, "crew on: %s: %v; it was given: %s\n", tail[0], err, line)
				return
			case try == 1:
				fmt.Fprintf(os.Stderr, "crew on: %v; trying again until it starts\n", err)
			}
			time.Sleep(onAgain) // an update is putting it in place: the event is not heard until it has run
		}
	})
}

// onAgain: how soon crew on tries a command that did not start once more.
var onAgain = time.Second

// watchCmd hands each event to fn and reconnects from the last pos, so a
// daemon restart loses nothing. An event counts as heard once fn is done with
// it, unless f.Acks: then fn's reader says so. Killed before that, the name's
// next watch gets it again.
func watchCmd(c *client.Client, f store.Filter, fn func(store.View)) error {
	var me struct{ Pos uint64 }
	q := "/api/whoami"
	if f.Room == "" { // only a room-less listener moves where the name resumes, so only it resumes there
		q += "?for=" + url.QueryEscape(f.For)
	}
	if err := c.Get(q, &me); err != nil {
		return err
	}
	after := me.Pos
	own := !f.Acks && f.For != "" && f.Room == ""
	// Said beside the events, the last one alone when several are done meanwhile: a busy daemon takes its time to answer.
	tell, told := make(chan uint64, 1), make(chan struct{})
	go func() {
		defer close(told)
		for pos := range tell {
			if own {
				c.Post("/api/heard", map[string]uint64{f.For: pos}, nil)
			}
		}
	}()
	defer func() { close(tell); <-told }()
	heard := func(pos uint64) {
		select {
		case <-tell:
		default:
		}
		tell <- pos
	}
	f.Acks = f.Acks || own
	for pause := time.Second; ; {
		var err error
		after, err = c.Watch(context.Background(), f, after, func(v store.View) {
			if !fold.Service(v.Kind) {
				fn(v)
			}
			if v.Kind != "notice" {
				heard(v.Pos)
			}
		})
		var refused *client.APIError
		if errors.Is(err, context.Canceled) || errors.As(err, &refused) {
			return err
		}
		pause = pauseAfter(pause, err)
		time.Sleep(pause)
		if errors.Is(err, io.ErrUnexpectedEOF) {
			heard(after) // what a stopping daemon did not take, or one killed took and had not written down yet
		}
	}
}

// pauseAfter: how long a listener waits to ask again: a second when its stream
// was cut, a restart; ever longer while no daemon comes up, for each try starts one.
func pauseAfter(last time.Duration, err error) time.Duration {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return time.Second
	}
	return min(2*last, 30*time.Second)
}
