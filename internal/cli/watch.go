package cli

// Commands that listen: a watch prints a name's events, on runs a command for each.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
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

// watchFor is crew watch: one name's events, or several names' in one process.
func watchFor(c *client.Client, as string, fl map[string]string) error {
	platform.OnOrphan(func() { os.Exit(0) }) // not on: Codex starts it in the background of a shell that exits
	session, _ := strconv.Atoi(fl["session"])
	forWhom := cmp.Or(fl["for"], as) // --as or CREW_AS names whom, as for every other command
	names := list(forWhom)
	if len(names) < 2 {
		if len(names) == 1 {
			forWhom = names[0] // without the comma left after it
		}
		if err := watchCmd(c, store.Filter{For: forWhom, Room: fl["room"], Session: session}, func(line string) { fmt.Println(line) }); !left(err) {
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
			err := watchCmd(c, store.Filter{For: n, Room: fl["room"], Session: session}, func(line string) {
				mu.Lock()
				defer mu.Unlock()
				fmt.Printf("%s\t%s\n", n, line)
			})
			mu.Lock()
			defer mu.Unlock()
			if left(err) {
				gone++
			}
			fmt.Fprintf(os.Stderr, "crew: %s: %v\n", n, err)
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
	if pid, _ := strconv.Atoi(fl["pid"]); pid > 0 {
		platform.OnExit(pid, func() { os.Exit(0) }) // the session it wakes is gone: so is the reason to wake it
	}
	return watchCmd(c, store.Filter{For: fl["for"], Room: fl["room"]}, func(line string) {
		argv := make([]string, len(tail))
		for i, a := range tail {
			argv[i] = strings.ReplaceAll(a, "{}", line)
		}
		for try := 1; ; try++ {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // one hung run must not hold every next event
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			err := cmd.Run()
			cancel()
			if err != nil {
				fmt.Fprintln(os.Stderr, "crew on:", err)
			}
			if err == nil || cmd.Process != nil || try == 10 {
				return
			}
			time.Sleep(time.Second) // it did not start, an update putting it in place: the event would be lost with it
		}
	})
}

// watchCmd hands one line per event to fn and reconnects from the last pos,
// so a daemon restart loses nothing.
func watchCmd(c *client.Client, f store.Filter, fn func(string)) error {
	var me struct{ Pos uint64 }
	q := "/api/whoami"
	if f.Room == "" { // only a room-less listener moves where the name resumes, so only it resumes there
		q += "?for=" + url.QueryEscape(f.For)
	}
	if err := c.Get(q, &me); err != nil {
		return err
	}
	after := me.Pos
	for pause := time.Second; ; {
		var err error
		after, err = c.Watch(context.Background(), f, after, func(v store.View) {
			if !fold.Service(v.Kind) {
				fn(client.Line(v))
			}
		})
		var refused *client.APIError
		if errors.Is(err, context.Canceled) || errors.As(err, &refused) {
			return err
		}
		pause = pauseAfter(pause, err)
		time.Sleep(pause)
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
