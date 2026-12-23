package api

import (
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
)

// pluginRoutes: what the Crew plugins bring: the flow, the rights, their connections and settings.
func (d *Daemon) pluginRoutes(mux *http.ServeMux) {
	s := d.Store
	// The flow the Crew plugins bring: the track's steps and words, the pipeline rooms.
	mux.HandleFunc("GET /api/flow", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, flow.Installed())
	})
	// Rights: anyone reads them; only the page changes them, so an agent cannot widen its own.
	mux.HandleFunc("GET /api/rights", func(w http.ResponseWriter, r *http.Request) {
		q, err := fold.LoadRights(d.Dir)
		if err != nil { // shown as none, one click on the page would save it so
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, q)
	})
	mux.HandleFunc("POST /api/rights", takes(func(r *http.Request, q fold.Rights) (any, error) {
		if !fromUI(r) {
			return nil, status{http.StatusForbidden, errors.New("rights are set on the page, by the human")}
		}
		if err := s.SaveRights(q); err != nil {
			return nil, err
		}
		return fold.LoadRights(d.Dir)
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
		for _, c := range flow.Installed().Connect {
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
	// What the plugins' settings hold, by setting: the page sets them and sees no secret; the socket reads them whole.
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{}
		for _, p := range flow.Installed().Plugins {
			for _, st := range p.Settings {
				m, err := agent.LoadSetting(d.Dir, st.Key)
				if err != nil {
					writeErr(w, http.StatusInternalServerError, err)
					return
				}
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
		st, ok := flow.Installed().Setting(q.Key)
		if !ok {
			return nil, errors.New("no plugin has the setting " + q.Key)
		}
		m, err := agent.SetRecord(d.Dir, st, q.Name, q.Fields)
		if err != nil {
			return nil, err
		}
		return agent.Seen(st, m), nil
	}))
}
