package api

import (
	"errors"
	"net/http"

	"github.com/rasa04/crew/web"
)

// pageRoutes: the page, what it is drawn with, and the notifications a device takes from it.
func (d *Daemon) pageRoutes(mux *http.ServeMux) {
	page := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY") // no page frames it to borrow a click; it frames nothing of its own
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		web.ServePage(w, r, http.StatusOK)
	}
	mux.HandleFunc("GET /{$}", page)
	mux.HandleFunc("GET /{room}", page) // a room's address: the page reads which from the path
	mux.HandleFunc("GET /-/settings", page)
	mux.HandleFunc("GET /-/crew", page) // Crew's own page on a phone, where / is the list of rooms
	mux.HandleFunc("GET /fonts/{file}", web.ServeFont)
	mux.HandleFunc("GET /sw.js", serveStatic("text/javascript; charset=utf-8", web.SW))
	mux.HandleFunc("GET /icon.png", serveStatic("image/png", web.Icon))
	// Notifications on a device: the page subscribes with the daemon's VAPID key.
	mux.HandleFunc("GET /api/push", func(w http.ResponseWriter, r *http.Request) {
		k, err := d.push.publicKey()
		answer(w, http.StatusInternalServerError, map[string]any{"key": k, "failed": d.push.failed()}, err)
	})
	mux.HandleFunc("POST /api/push", takes(func(r *http.Request, q struct {
		pushSub
		Off bool   `json:"off"`
		Old string `json:"old"` // a renewal, the worker's or the page's as it opens: the endpoint this one replaces, its own if none
	}) (any, error) {
		if !fromUI(r) { // the page or its worker: same origin, with the cookie
			return nil, status{http.StatusForbidden, errors.New("notifications are turned on on the page")}
		}
		if q.Off {
			return map[string]bool{"ok": true}, d.push.drop(q.Endpoint)
		}
		q.Origin, q.Session = r.Header.Get("Origin"), ""
		if h := sessionOf(r); h != "" {
			q.Session = session{Hash: h}.id()
		}
		if err := d.push.add(q.pushSub, q.Old); err != nil {
			return nil, err
		}
		if q.Old != "" { // nothing was turned on: no notice
			return map[string]bool{"ok": true}, nil
		}
		// The first one now, so the human sees it arrive on the device turning it on.
		if err := d.push.send(q.pushSub, d.push.noticeFor(q.Lang, "on", "", "")); err != nil {
			d.push.drop(q.Endpoint)
			return nil, status{http.StatusBadGateway, err}
		}
		return map[string]bool{"ok": true}, nil
	}))
}
