package platform

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"time"
)

// Quiet is a log's output that says a line again only an hour after the last like it, with how many came meanwhile: a
// device asleep wrote the same one 199 times over, and the one that mattered was not found among them.
type Quiet struct {
	W    io.Writer
	now  func() time.Time // a test's own
	held map[string]*heldLine
}

type heldLine struct {
	at   time.Time
	last []byte
	n    int
}

// newEach: what differs in lines of the same trouble: a port of the machine's choice, the wait before the next try, the
// name WriteFile gives what it writes until it is whole.
var newEach = regexp.MustCompile(`:\d{5}\b|retry in \S+|\.\d+\.tmp\b`)

const stamp = len("2006/01/02 15:04:05 ")

// Write takes one line of package log, which calls it for one at a time.
func (q *Quiet) Write(b []byte) (int, error) {
	now := time.Now()
	if q.now != nil {
		now = q.now()
	}
	if q.held == nil {
		q.held = map[string]*heldLine{}
	}
	for k, h := range q.held {
		if now.Sub(h.at) < time.Hour {
			continue
		}
		delete(q.held, k)
		if h.n > 0 {
			fmt.Fprintf(q.W, "%s (%d like it in the hour)\n", bytes.TrimSpace(h.last), h.n)
		}
	}
	line, _, _ := bytes.Cut(b, []byte{'\n'}) // a panic's trace goes with its first line
	k := newEach.ReplaceAllString(string(line[min(stamp, len(line)):]), "#")
	if h := q.held[k]; h != nil {
		h.n, h.last = h.n+1, bytes.Clone(line)
		return len(b), nil
	}
	q.held[k] = &heldLine{at: now}
	// The rest of a line of several goes in from the edge: what begins one there is the runtime's word on how the
	// daemon fell, and the next start passes it on (api.crashed). A peer's answer is in this log too.
	if _, err := q.W.Write(append(bytes.ReplaceAll(bytes.TrimSuffix(b, []byte{'\n'}), []byte{'\n'}, []byte("\n\t")), '\n')); err != nil {
		return 0, err
	}
	return len(b), nil
}
