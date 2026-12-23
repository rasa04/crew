package api

import (
	"cmp"
	"net/http"
	"os"
	"time"

	"github.com/rasa04/crew/internal/loop"
)

// loopRoutes: loops, which run commands: only local tools start and change them.
func (d *Daemon) loopRoutes(mux *http.ServeMux) {
	s := d.Store
	// Loops run commands, so only local tools start and stop them; the page
	// stops a loop by writing "stop" to it.
	mux.HandleFunc("GET /api/loops", func(w http.ResponseWriter, r *http.Request) {
		type view struct {
			loop.Loop
			Now    string       `json:"now,omitempty"` // where what it watches stands, as its watcher keeps it
			Checks []loop.Check `json:"checks"`
			Next   int64        `json:"next"` // its next look (unix ms): the soonest of what it asks, at its next run
		}
		out := []view{}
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
}
