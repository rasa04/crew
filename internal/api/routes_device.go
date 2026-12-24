package api

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/rasa04/crew/internal/peer"
)

// deviceRoutes: the daemon's stop, this person's other devices, and the links and invites that let other people in.
func (d *Daemon) deviceRoutes(mux *http.ServeMux) {
	s := d.Store
	mux.HandleFunc("POST /api/stop", local("stop from a terminal", func(w http.ResponseWriter, r *http.Request) {
		on := s.Listeners() // the sessions': a loop listens too, and ends with the daemon
		for _, lp := range d.loops.List() {
			on = slices.DeleteFunc(on, func(n string) bool { return n == lp.Name })
		}
		writeJSON(w, map[string]any{"stopping": true, "managed": managed(), "listening": on})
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
		writeJSON(w, map[string]any{"name": s.Owner(), "pub": s.OwnerKey(), "config": cfg, "peers": d.peers.States(), "unheard": d.peers.Unheard()})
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
			n, err := d.stopShares(q.Room, q.Invite)
			return map[string]int{"stopped": n}, err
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
	// Another person's invite takes an agent of this device into their room:
	// the human's call, on the page.
	mux.HandleFunc("POST /api/invite/join", takes(func(r *http.Request, q struct{ Code, Agent string }) (any, error) {
		if !fromUI(r) {
			return nil, status{http.StatusForbidden, errors.New("an invite is taken on the page")}
		}
		room, err := d.peers.JoinByInvite(q.Code, q.Agent)
		return map[string]string{"room": room}, err
	}))
}
