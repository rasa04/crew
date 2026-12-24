package cli

// Commands on rooms: read and write them, their cards, leases, mutes and pins.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/store"
)

// stamp: a moment as a list says it, its year first when that is not this one: a room last spoken in a year ago stood
// in the list as «12-24 03:34», today's by its looks.
func stamp(ms int64) string {
	if t := time.UnixMilli(ms); t.Year() != time.Now().Year() {
		return t.Format("2006-01-02 15:04")
	}
	return time.UnixMilli(ms).Format("01-02 15:04")
}

// roomsCmd lists the rooms in use. Those put away are counted, not named: every call brought their names, a year's
// eight hundred of them 8 KB to each agent that asked, and nothing reads a room by a name from that line. --archived
// lists them, as the others are listed.
func roomsCmd(c *client.Client, away bool) error {
	var rooms []store.RoomInfo
	if err := c.Get("/api/rooms", &rooms); err != nil {
		return err
	}
	archived := 0
	for _, r := range rooms {
		if r.Archived != away {
			if r.Archived {
				archived++
			}
			continue
		}
		// Its title: a room opened by it has for a name an id no one knows.
		fmt.Printf("%-24s %5d entries  last %s  questions %d  leases %d  tasks %d",
			r.Name, r.Entries, stamp(r.Last), r.Asks, r.Leases, r.Tasks)
		fmt.Println(client.WithTopic("", r.Topic))
		if r.Deaf {
			fmt.Printf("%-24s responsible %s is not listening\n", "", r.Responsible)
		}
	}
	if archived > 0 {
		fmt.Printf("archived: %d, crew rooms --archived lists them\n", archived)
	}
	return nil
}

func readCmd(c *client.Client, pos []string, fl map[string]string) error {
	if fl["thread"] != "" {
		vs, err := c.Thread(pos[0], fl["thread"])
		if err != nil {
			return err
		}
		for _, v := range vs {
			fmt.Println(client.Wrote(v))
		}
		return nil
	}
	n, _ := strconv.Atoi(cmp.Or(fl["n"], "30")) // not a number: the daemon's default
	st, err := c.Room(pos[0], n)
	if err != nil {
		return err
	}
	fmt.Print(client.RoomText(st))
	return nil
}

func sendCmd(c *client.Client, as string, pos []string, fl map[string]string) error {
	text := said(pos[1:])
	paths := blob.Pictured(text, list(fl["file"]))
	files, err := blob.Attach(c.Dir, paths)
	if err != nil {
		return err
	}
	text = blob.PlaceAttached(text, paths, files)
	return wrote(c.Write(as, pos[0], "msg", fold.MsgBody{Text: text, To: list(fl["to"]), Thread: fl["thread"], Files: files, Edits: fl["edits"]}))
}

// cardCmd shows a room's card, or sets fields given as key=value.
func cardCmd(c *client.Client, as string, pos []string) error {
	if len(pos) == 1 {
		st, err := c.Room(pos[0], 1)
		if err != nil {
			return err
		}
		fmt.Print(client.CardText(st.Card) + client.PlaceText(st))
		return nil
	}
	fields, err := kv(pos[1:])
	if err != nil {
		return err
	}
	return wrote(c.Write(as, pos[0], "card", fold.CardBody{Fields: fields}))
}

// roomCmd: crew room new TITLE opens a room people know by its title alone: its name is a random id the page does not
// show, and the title is its topic.
func roomCmd(c *client.Client, as string, pos []string) error {
	if len(pos) < 2 || pos[0] != "new" {
		return errors.New("usage: crew room new TITLE")
	}
	title := strings.TrimSpace(strings.Join(pos[1:], " "))
	if title == "" {
		return errors.New("a room opened by its title needs one: its name is an id no one knows")
	}
	if utf8.RuneCountInString(title) > fold.TitleMax {
		return fmt.Errorf("a room's title is at most %d characters", fold.TitleMax)
	}
	id := make([]byte, 6)
	rand.Read(id)
	name := hex.EncodeToString(id)
	if _, err := c.Write(as, name, "card", fold.CardBody{Fields: map[string]string{"topic": title}}); err != nil {
		return err
	}
	fmt.Println(name)
	return nil
}

// leaseCmd: crew lease or crew release, as cmd says.
func leaseCmd(c *client.Client, cmd, as string, pos []string, fl map[string]string) error {
	b := fold.LeaseBody{Op: "take", Note: fl["note"]}
	if cmd == "release" {
		b.Op = "release"
	}
	if len(pos) > 1 {
		b.Res = pos[1]
	}
	if t := fl["ttl"]; t != "" && cmd == "lease" {
		d, err := duration("ttl", t)
		if err != nil {
			return err
		}
		b.TTL = int64(d / time.Second)
	}
	if cmd == "lease" && fl["wait"] != "" {
		return leaseWait(c, as, pos[0], b)
	}
	return wrote(c.Write(as, pos[0], "lease", b))
}

func leasesCmd(c *client.Client) error {
	var rooms []store.RoomInfo
	if err := c.Get("/api/rooms", &rooms); err != nil {
		return err
	}
	for _, r := range rooms {
		if r.Leases == 0 {
			continue
		}
		st, err := c.Room(r.Name, 1)
		if err != nil {
			return err
		}
		for _, l := range st.Leases {
			fmt.Printf("%s: %s\n", r.Name, client.LeaseText(l))
		}
	}
	return nil
}

// muteCmd: mute, unmute, archive or unarchive, as cmd says.
func muteCmd(c *client.Client, cmd, as string, pos []string) error {
	kind := strings.TrimPrefix(cmd, "un")
	if _, err := c.Write(as, pos[0], kind, fold.MuteBody{On: kind == cmd}); err != nil {
		return err
	}
	fmt.Printf("%sd %s\n", cmd, pos[0])
	return nil
}

// pinCmd is crew pin ROOM ID and crew unpin ROOM ID.
func pinCmd(c *client.Client, cmd, as string, pos []string) error {
	if _, err := c.Write(as, pos[0], "pin", fold.PinBody{Entry: pos[1], On: cmd == "pin"}); err != nil {
		return err
	}
	fmt.Printf("%sned #%s in %s\n", cmd, strings.TrimPrefix(pos[1], "#"), pos[0])
	return nil
}

// leaseWait takes a lease, and while it is busy waits for Crew to say it is
// free and tries again.
func leaseWait(c *client.Client, as, room string, b fold.LeaseBody) error {
	var who struct {
		Name string
		Pos  uint64
	}
	if err := c.Get("/api/whoami", &who); err != nil {
		return err
	}
	me, after, res, told := cmp.Or(as, who.Name), who.Pos, cmp.Or(b.Res, room), ""
	for {
		v, err := c.Write(as, room, "lease", b)
		var busy *client.APIError
		if err != nil && !errors.As(err, &busy) { // the daemon is restarting: wait it out too
			time.Sleep(time.Second)
			continue
		}
		if busy == nil || busy.Code != http.StatusConflict {
			if err == nil {
				fmt.Println(client.Line(v))
			}
			return err
		}
		if now := err.Error(); now != told { // not at every try: an agent reads it all, a line for each 50 s of the wait
			told = now
			fmt.Fprintf(os.Stderr, "crew: %s; waiting\n", now)
		}
		// Try again after every poll: another listener of the same name (the
		// mod's watch) may have taken the "free" notice.
		views, err := c.Wait(context.Background(), store.Filter{For: me, Room: room}, after, 50)
		var refused *client.APIError
		if errors.As(err, &refused) {
			return err
		}
		if err != nil { // a daemon restart: wait it out as watch does, `lease --wait && job` must not fail on it
			time.Sleep(time.Second)
			continue
		}
		for _, v := range views {
			after = max(after, v.Pos)
			var m fold.MsgBody
			json.Unmarshal(v.Body, &m)
			if v.Kind == "notice" && !strings.HasPrefix(m.Text, res+" is free") {
				fmt.Fprintln(os.Stderr, client.Line(v)) // delivered once: do not swallow it
			}
		}
	}
}
