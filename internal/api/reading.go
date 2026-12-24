package api

import (
	"encoding/json"
	"fmt"
	"hash/maphash"
	"sync"

	"github.com/rasa04/crew/internal/store"
)

// readings: what the page was given of rooms lately, each reading its entries' sums by a name of its own. The page
// reads the open room at every event, and one of its 300 entries is new: told which reading it has (had=), it is sent
// the entries it has as runs, [from, how many], and the rest whole. Entries are told apart by all they read as, so an
// edit's, an answer's, a new name's changes go as a new entry does.
type readings struct {
	mu    sync.Mutex
	by    map[string][]uint64
	names []string // oldest first, to forget the oldest
}

var sumSeed = maphash.MakeSeed()

// since: st for a page that has reading had, "" when it has none; all of it once had is forgotten, as by a restart.
// A tool tells of none, and has the room as it is.
func (l *readings) since(st *store.RoomState, had []string) any {
	if len(had) == 0 {
		return st
	}
	l.mu.Lock()
	was := l.by[had[0]]
	l.mu.Unlock()
	at := make(map[uint64]int, len(was))
	for i, sum := range was {
		at[sum] = i
	}
	sums, entries := make([]uint64, len(st.Entries)), []any{}
	var run *[2]int
	for i, v := range st.Entries {
		raw, _ := json.Marshal(v)
		sums[i] = maphash.Bytes(sumSeed, raw)
		switch j, ok := at[sums[i]]; {
		case !ok:
			run, entries = nil, append(entries, json.RawMessage(raw))
		case run != nil && j == run[0]+run[1]:
			run[1]++
		default:
			run = &[2]int{j, 1}
			entries = append(entries, run)
		}
	}
	name := fmt.Sprintf("%x", maphash.Bytes(sumSeed, fmt.Append(nil, sums)))
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.by == nil {
		l.by = map[string][]uint64{}
	}
	if l.by[name] == nil {
		l.by[name], l.names = sums, append(l.names, name)
	}
	if len(l.names) > 200 {
		delete(l.by, l.names[0])
		l.names = l.names[1:]
	}
	return struct {
		*store.RoomState
		Entries []any  `json:"entries"`
		Reading string `json:"reading"`
	}{st, entries, name}
}
