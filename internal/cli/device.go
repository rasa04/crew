package cli

// Commands on this device: its page's password, its share links, its peers,
// its daemon's restart and the files nothing names.

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/api"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/journal"
	"github.com/rasa04/crew/internal/peer"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

func gcCmd(dir string, yes bool) error {
	if yes && inAgent() {
		return errors.New("deleting files is the human's decision: run crew gc --yes in a terminal of your own")
	}
	n, size, err := store.GC(dir, yes, time.Now())
	if err != nil {
		return err
	}
	mb := float64(size) / (1 << 20)
	if yes {
		fmt.Printf("deleted %d files, %.1f MB\n", n, mb)
	} else {
		fmt.Printf("%d files, %.1f MB: no entry or avatar names them, older than a day; crew gc --yes deletes them\n", n, mb)
	}
	return nil
}

// passwordCmd: crew password sets the username and password other devices
// sign in to the page by; every session open ends.
func passwordCmd(c *client.Client) error {
	if inAgent() {
		return errors.New("the password to Crew is the human's: run crew password in a terminal of your own")
	}
	var acct struct{ User string }
	if err := c.Get("/api/account", &acct); err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	fmt.Fprint(os.Stderr, "Username")
	if acct.User != "" {
		fmt.Fprintf(os.Stderr, " [%s]", acct.User)
	}
	fmt.Fprint(os.Stderr, ": ")
	user, _ := in.ReadString('\n')
	user = cmp.Or(strings.TrimSpace(user), acct.User)
	pass, again := readSecret(in, "Password: "), readSecret(in, "Again: ")
	if pass != again {
		return errors.New("the two passwords differ")
	}
	if err := c.Post("/api/account", map[string]string{"user": user, "password": pass}, nil); err != nil {
		return err
	}
	var urls []string
	c.Get("/api/addresses", &urls)
	fmt.Printf("set: sign in as %s at %s\n", user, strings.Join(urls, " "))
	return nil
}

// readSecret reads a line with the terminal's echo off, where stty turns it off.
func readSecret(in *bufio.Reader, prompt string) string {
	fmt.Fprint(os.Stderr, prompt)
	stty := func(arg string) error { c := exec.Command("stty", arg); c.Stdin = os.Stdin; return c.Run() }
	if stty("-echo") == nil {
		defer func() { stty("echo"); fmt.Fprintln(os.Stderr) }()
	}
	s, _ := in.ReadString('\n')
	return strings.TrimRight(s, "\r\n")
}

// shareCmd: crew share ROOM, crew share stop ROOM, or crew shares, as cmd says.
func shareCmd(c *client.Client, cmd string, pos []string, fl map[string]string) error {
	// Showing a room to someone outside your devices is the human's call.
	if inAgent() {
		return errors.New("sharing a room is the human's decision: run crew share in a terminal of your own (a ! command in Claude Code runs inside the agent's session and counts as the agent)")
	}
	if cmd == "shares" {
		var all []api.Share
		if err := c.Get("/api/shares", &all); err != nil {
			return err
		}
		for _, sh := range all {
			kind := ""
			if sh.Invite {
				kind = ", an invite"
			} else if sh.Tree {
				kind = ", with its folder"
			}
			fmt.Printf("%s until %s%s\n", sh.Room, stamp(sh.Until), kind)
		}
		return nil
	}
	if err := need(cmd, pos, 1); err != nil {
		return err
	}
	if len(pos) == 2 && pos[0] != "stop" {
		return errors.New("usage: crew share ROOM [--hours 8] | crew share stop ROOM; a room's title of several words goes in quotes")
	}
	if len(pos) == 2 {
		var links, invites struct{ Stopped int }
		if err := c.Post("/api/share", map[string]any{"room": pos[1], "stop": true}, &links); err != nil {
			return err
		}
		if err := c.Post("/api/share", map[string]any{"room": pos[1], "stop": true, "invite": true}, &invites); err != nil {
			return err
		}
		fmt.Printf("revoked %d link(s) and %d invite(s) to %s\n", links.Stopped, invites.Stopped, pos[1])
		return nil
	}
	hours, err := strconv.ParseFloat(cmp.Or(fl["hours"], "0"), 64) // 0: the daemon's default
	if err != nil || !(hours >= 0) {
		return fmt.Errorf("--hours %s: a number of hours, 8 or 0.5", fl["hours"])
	}
	var out struct {
		Until int64
		Urls  []string
	}
	if err := c.Post("/api/share", map[string]any{"room": pos[0], "hours": hours}, &out); err != nil {
		return err
	}
	fmt.Printf("read-only link to %s until %s; send one that the viewer's network reaches:\n", pos[0], stamp(out.Until))
	for _, u := range out.Urls {
		fmt.Println("  " + u)
	}
	return nil
}

// peerCmd shows or edits peers.json; edits restart the daemon to apply.
func peerCmd(c *client.Client, dir string, pos []string) error {
	if len(pos) == 0 {
		var out struct {
			Name    string
			Pub     string
			Config  peer.Config
			Peers   []peer.State
			Unheard string
		}
		if err := c.Get("/api/peers", &out); err != nil {
			return err
		}
		fmt.Printf("this device: %s %s\n", out.Name, out.Pub)
		if out.Unheard != "" {
			fmt.Printf("not listening on %s, it tries again every 10 s: %s\n", out.Config.Listen, out.Unheard)
		} else if out.Config.Listen != "" {
			fmt.Printf("listening on %s for %d key(s)\n", out.Config.Listen, len(out.Config.Allow))
		}
		for _, p := range out.Peers {
			state := "connected"
			if !p.Connected {
				state = "down: " + p.Error
			} else if p.Error != "" {
				state += ", but " + p.Error
			}
			fmt.Printf("peer %s %s… %s", p.Addr, journal.Short(p.Pub), state)
			if p.LastSync > 0 {
				fmt.Printf(", last sync %s", time.UnixMilli(p.LastSync).Format("15:04:05"))
			}
			if p.Build != "" {
				fmt.Printf(", build %s", p.Build)
			}
			if p.Room != "" {
				fmt.Printf("; %s's room %s, by invite", p.Name, p.Room)
			}
			fmt.Println()
		}
		for _, g := range out.Config.Guests {
			fmt.Printf("guest %s with agent %s in %s, by invite\n", g.Name, g.AgentName, g.Room)
		}
		return nil
	}
	cfg, err := peer.LoadConfig(dir)
	if err != nil {
		return err
	}
	arg := func(i int) (string, error) {
		if len(pos) <= i {
			return "", fmt.Errorf("peer %s needs %d argument(s)", pos[0], i)
		}
		return pos[i], nil
	}
	key := func(i int) (string, error) {
		pub, err := arg(i)
		pub = strings.ToLower(pub)
		if err == nil && !journal.IsHexID(pub, 64) {
			err = errors.New("a key is 64 hex characters, see `crew peer` on the other device")
		}
		return pub, err
	}
	at := func(i int) (string, error) {
		addr, err := arg(i)
		if _, port, bad := net.SplitHostPort(addr); err == nil && (bad != nil || port == "") {
			err = fmt.Errorf("%q: an address is IP:port, as 100.64.0.5:7879", addr)
		}
		return addr, err
	}
	device := false // a drop of this person's own device, not of a room joined by invite
	most := 2       // the word and its argument
	if pos[0] == "dial" {
		most = 3
	}
	if len(pos) > most {
		return fmt.Errorf("peer %s: %q is one argument too many", pos[0], pos[most])
	}
	switch pos[0] {
	case "invite":
		var out struct{ Code string }
		if err := c.Post("/api/peer/invite", nil, &out); err != nil {
			return err
		}
		fmt.Printf("on your other device, within 15 minutes, once:\n  crew peer join %s\n", out.Code)
		return nil
	case "join":
		code, err := arg(1)
		if err != nil {
			return err
		}
		var d peer.Dial
		if err := c.Post("/api/peer/join", map[string]string{"code": code}, &d); err != nil {
			return err
		}
		fmt.Printf("joined %s at %s; restarting the daemon\n", cmp.Or(d.Name, journal.Short(d.Pub)+"…"), d.Addr)
		return restart(c, dir)
	case "listen":
		cfg.Listen = ""
		if a, _ := arg(1); a != "off" {
			if cfg.Listen, err = at(1); err != nil {
				return err
			}
		}
	case "allow":
		pub, err := key(1)
		if err != nil {
			return err
		}
		if !slices.Contains(cfg.Allow, pub) {
			cfg.Allow = append(cfg.Allow, pub)
		}
	case "dial":
		addr, err := at(1)
		if err != nil {
			return err
		}
		pub, err := key(2)
		if err != nil {
			return err
		}
		cfg.Dial = slices.DeleteFunc(cfg.Dial, func(d peer.Dial) bool { return d.Pub == pub })
		cfg.Dial = append(cfg.Dial, peer.Dial{Addr: addr, Pub: pub})
	case "drop":
		a, err := arg(1)
		if err != nil {
			return err
		}
		// A key whole, or its start as crew peer prints it.
		here := slices.Clone(cfg.Allow)
		for _, d := range cfg.Dial {
			here = append(here, d.Pub)
		}
		slices.Sort(here)
		here = slices.Compact(here)
		start := strings.TrimSuffix(a, "…") // none at all (drop "$UNSET") is the start of every key, and of the only one here
		named := slices.DeleteFunc(slices.Clone(here), func(k string) bool { return start == "" || !strings.HasPrefix(k, start) })
		if len(named) != 1 {
			return fmt.Errorf("%q is the key of %d peers, nothing dropped; the keys here: %s", a, len(named), strings.Join(here, " "))
		}
		pub := named[0]
		device = slices.Contains(cfg.Trust().Devices, pub)
		cfg.Allow = slices.DeleteFunc(cfg.Allow, func(k string) bool { return k == pub })
		cfg.Dial = slices.DeleteFunc(cfg.Dial, func(d peer.Dial) bool { return d.Pub == pub })
	default:
		return fmt.Errorf("unknown peer command %q", pos[0])
	}
	if err := peer.SaveConfig(dir, cfg); err != nil {
		return err
	}
	fmt.Println("saved; restarting the daemon")
	if device && len(cfg.Trust().Devices) > 0 { // each keeps a list of its own: one that lets the key in still hands it every room
		fmt.Println("your other devices may still let that key in: run crew peer drop on each of them too")
	}
	return restart(c, dir)
}

// stopCmd stops the daemon; with none up it starts none to stop, whose loops
// would run.
func stopCmd(dir string) error {
	if f, err := platform.LockFile(filepath.Join(dir, "lock")); !errors.Is(err, platform.ErrLocked) {
		if err == nil {
			f.Close()
		}
		fmt.Println("no daemon runs")
		return nil
	}
	c, err := client.Dial(dir)
	if err != nil {
		return err
	}
	back, err := stop(c, dir)
	if err != nil {
		return err
	}
	// It is back in a second, and whoever stopped it to move its folder would not know.
	switch {
	case back.Managed:
		fmt.Println("stopped; the service manager that runs crew serve starts it again: to keep it down, stop it there")
	case len(back.Listening) > 0:
		fmt.Printf("stopped; a session here listens for %s and starts it again: to keep it down, end that session first\n", strings.Join(back.Listening, ", "))
	}
	return nil
}

// stop asks the daemon to stop and returns once it let go of the folder, with who brings it back.
func stop(c *client.Client, dir string) (back struct {
	Managed   bool
	Listening []string
}, err error) {
	sock := filepath.Join(dir, "crew.sock")
	was, _ := os.Stat(sock)
	if err := c.Post("/api/stop", nil, &back); err != nil {
		return back, err
	}
	// The old daemon lets go of its lock last; a new one started before that
	// finds it taken and quits.
	for range 100 {
		if f, err := platform.LockFile(filepath.Join(dir, "lock")); err == nil {
			f.Close()
			break
		}
		if now, err := os.Stat(sock); err == nil && was != nil && !(os.SameFile(was, now) && was.ModTime().Equal(now.ModTime())) {
			break // a managed one is back, and holds the lock already
		}
		time.Sleep(50 * time.Millisecond)
	}
	return back, nil
}

// restart stops the daemon and dials a new one, which reads peers.json.
func restart(c *client.Client, dir string) error {
	if _, err := stop(c, dir); err != nil {
		return err
	}
	_, err := client.Dial(dir) // a managed one is brought back by its service manager: waited for
	return err
}
