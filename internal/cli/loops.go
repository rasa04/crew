package cli

// Commands on loops: start, repoint, stop and list them.

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/loop"
)

func loopStop(c *client.Client, as, name string) error {
	if err := c.Post("/api/loop/stop", map[string]string{"name": name, "by": as}, nil); err != nil {
		return err
	}
	fmt.Println("stopped", name)
	return nil
}

func loopsCmd(c *client.Client, dir string) error {
	var all []loop.Loop
	if err := c.Get("/api/loops", &all); err != nil {
		return err
	}
	slices.SortFunc(all, func(a, b loop.Loop) int { return cmp.Compare(a.Name, b.Name) })
	for _, lp := range all {
		ran := "not yet"
		if lp.Ran > 0 {
			ran = time.Since(time.UnixMilli(lp.Ran)).Round(time.Second).String() + " ago"
		}
		if next := time.Until(time.UnixMilli(lp.Ran).Add(lp.Pace())).Round(time.Second); lp.Offline != "" { // it asks every minute, whatever its pace
			ran += ", waits for " + lp.Offline + " to answer"
		} else if lp.Ran > 0 && next <= 0 {
			ran += ", due now"
		} else if lp.Ran > 0 {
			ran += ", next in " + next.String()
		}
		if lp.ErrAt > 0 && lp.Err == "" { // the room hears it once it lasts
			ran += ", fails since " + time.UnixMilli(lp.ErrAt).Format("15:04")
		}
		now, _ := os.ReadFile(loop.NowPath(dir, lp.Name)) // a watcher's: where things stand, as the page shows it
		fmt.Printf("%s in %s → %s, %s; ran %s, ends %s\n  %s\n",
			lp.Name, lp.Room, strings.Join(lp.To, ","), loop.Describe(lp), ran, stamp(lp.Ends), loop.FirstLine(cmp.Or(lp.Err, string(now), lp.Last))) // failing now: its error, not the last good report
	}
	return nil
}

func loopCmd(c *client.Client, as string, pos []string, fl map[string]string, tail []string) error {
	if len(pos) != 2 || len(tail) == 0 {
		return errors.New("usage: crew loop ROOM NAME --every 2m [--slowest 15m] [--until RE] [--max 24h] [--timeout 10m] [--to a,b] -- CMD ARGS")
	}
	lp := loop.Loop{Room: pos[0], Name: pos[1], Until: fl["until"], To: list(fl["to"]), Cmd: tail}
	if len(lp.To) == 0 && as != "" {
		lp.To = []string{as}
	}
	var err error
	for k, d := range map[string]*time.Duration{"every": &lp.Every, "max": &lp.Max, "slowest": &lp.Slowest, "timeout": &lp.Timeout} {
		if v := fl[k]; v != "" {
			if *d, err = time.ParseDuration(v); err != nil {
				return fmt.Errorf("--%s: %w", k, err)
			}
		}
	}
	if lp.Every == 0 {
		lp.Every = 5 * time.Minute
	}
	if err := pinProgram(lp.Cmd); err != nil {
		return err
	}
	if lp.Dir, err = os.Getwd(); err != nil {
		return err
	}
	if err := c.Post("/api/loop", lp, &lp); err != nil {
		return err
	}
	fmt.Printf("loop %s in %s → %s, %s; ends %s\n", lp.Name, lp.Room, strings.Join(lp.To, ","), loop.Describe(lp), stamp(lp.Ends))
	return nil
}

// pinProgram: the daemon has its own PATH and directory, so a loop's program is found by this shell's.
func pinProgram(cmd []string) error {
	at, err := exec.LookPath(cmd[0])
	if err != nil && strings.ContainsAny(cmd[0], " |") {
		return fmt.Errorf("%w; a line of shell goes as: -- sh -c '…'", err)
	} else if err != nil {
		return err
	}
	cmd[0], err = filepath.Abs(at)
	return err
}

// loopRepoint: crew loop NAME -- CMD gives a running loop another command,
// pinned to this shell's PATH and directory as a new loop's is; the rest of
// it stays.
func loopRepoint(c *client.Client, name string, cmd []string) error {
	if err := pinProgram(cmd); err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	var lp loop.Loop
	if err := c.Post("/api/loop/cmd", map[string]any{"name": name, "cmd": cmd, "dir": dir}, &lp); err != nil {
		return err
	}
	fmt.Printf("loop %s now runs %s\n", lp.Name, strings.Join(lp.Cmd, " "))
	return nil
}
