package platform

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

// Lines of the same trouble stand in the log once an hour, with how many there were; another trouble at once.
func TestQuietLog(t *testing.T) {
	var out bytes.Buffer
	now := time.Now()
	l := log.New(&Quiet{W: &out, now: func() time.Time { return now }}, "", log.LstdFlags)
	for i := range 200 {
		l.Printf("peer 100.64.0.7:7879: read tcp 100.64.0.1:%d->100.64.0.7:7879: i/o timeout; retry in %s", 50000+i, time.Duration(i)*time.Second)
		now = now.Add(10 * time.Second)
	}
	l.Print("peer 100.64.0.8:7879: read tcp: i/o timeout") // another device
	l.Print("waits: open waits.json.2113310030.tmp: no space left on device")
	l.Print("waits: open waits.json.94.tmp: no space left on device")
	l.Print("loop AI-5049: no such command")
	l.Print("loop AI-5050: no such command")
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 || !strings.Contains(lines[1], "100.64.0.8") || !strings.Contains(lines[4], "AI-5050") {
		t.Fatalf("%d lines:\n%s", len(lines), out.String())
	}
	now = now.Add(time.Hour)
	l.Print("peer 100.64.0.7:7879: read tcp 100.64.0.1:60001->100.64.0.7:7879: i/o timeout; retry in 1s")
	if s := out.String(); !strings.Contains(s, "50199->100.64.0.7:7879: i/o timeout; retry in 3m19s (199 like it in the hour)\n") || !strings.Contains(s, "60001") {
		t.Errorf("the count:\n%s", s)
	}
}
