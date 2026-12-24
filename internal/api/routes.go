package api

import (
	"encoding/json"
	"errors"
	"net/http"
)

func fromUI(r *http.Request) bool { return r.Context().Value(ctxKey{}) != nil }

// sessionOf: the page's session, "" for one signed in by the token or a local tool.
func sessionOf(r *http.Request) string { s, _ := r.Context().Value(ctxKey{}).(string); return s }

// local refuses the page a call only local tools make; why says where it belongs.
func local(why string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if fromUI(r) {
			writeErr(w, http.StatusForbidden, errors.New(why))
			return
		}
		h(w, r)
	}
}

func (d *Daemon) routes() *http.ServeMux {
	mux := http.NewServeMux()
	d.pageRoutes(mux)
	d.accountRoutes(mux)
	d.deviceRoutes(mux)
	d.loopRoutes(mux)
	d.roomRoutes(mux)
	d.agentRoutes(mux)
	d.pluginRoutes(mux)
	return mux
}

// status: an error that answers with its own status; any other is a 400.
type status struct {
	code int
	error
}

// takes reads a JSON body into Q and answers what f returns, as JSON; an
// error answers 400, or the code a status carries.
func takes[Q any](f func(r *http.Request, q Q) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var q Q
		if err := readJSON(r, &q); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		v, err := f(r, q)
		answer(w, http.StatusBadRequest, v, err)
	}
}

// answer writes v as JSON, or err with code, or with the code a status carries.
func answer(w http.ResponseWriter, code int, v any, err error) {
	var st status
	switch {
	case errors.As(err, &st):
		writeErr(w, st.code, st.error)
	case err != nil:
		writeErr(w, code, err)
	default:
		writeJSON(w, v)
	}
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}
