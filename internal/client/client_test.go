package client

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rasa04/crew/internal/store"
)

// A daemon stopped between taking a connection and reading it: a read is asked again, for a shared watch died of it and
// its agent stayed deaf; a write is not, for it may have been done.
func TestAReadCutIsAskedAgain(t *testing.T) {
	dir, err := os.MkdirTemp("", "crew") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var reads, writes atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/room" && reads.Add(1) == 1, r.URL.Path == "/api/post" && writes.Add(1) == 1:
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		default:
			w.Write([]byte("{}"))
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	c := Socket(dir)
	c.waits = true
	if _, err := c.Room("r", 1); err != nil || reads.Load() != 2 {
		t.Errorf("a read cut: %v after %d", err, reads.Load())
	}
	if err := c.Post("/api/post", nil, nil); err == nil || !strings.Contains(err.Error(), "may have been done") || writes.Load() != 1 {
		t.Errorf("a write cut: %v after %d", err, writes.Load())
	}
}

// After go install and before crew stop the old daemon runs on: what only the new build knows came back as «404 Not Found».
func TestAnOlderDaemonIsNamed(t *testing.T) {
	dir, err := os.MkdirTemp("", "crew") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/room", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"no room r"}`)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()
	c := Socket(dir)
	for _, path := range []string{"/api/heard", "/api/room"} { // a route it has not, a method it does not take
		if err := c.Post(path, nil, nil); err == nil || !strings.Contains(err.Error(), "another build of Crew") || !strings.Contains(err.Error(), "crew stop") {
			t.Errorf("POST %s: %v", path, err)
		}
	}
	if _, err := c.Room("r", 1); err == nil || err.Error() != "no room r" {
		t.Errorf("a refusal of its own: %v", err)
	}
}

// cutFirst closes its first connection unread, as a daemon killed with a request on its way in.
type cutFirst struct {
	net.Listener
	n atomic.Int32
}

func (l *cutFirst) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil || l.n.Add(1) > 1 {
			return c, err
		}
		time.Sleep(50 * time.Millisecond) // the request is on its way, more of it than the socket holds
		c.Close()
	}
}

// A daemon gone with a write half sent: the write is not sent again. Its error is the network's own, as a failed dial's
// is, and taken for one it put the same words in the room twice.
func TestAWriteCutHalfSentIsNotRepeated(t *testing.T) {
	dir, err := os.MkdirTemp("", "crew") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/post" {
			writes.Add(1)
		}
		w.Write([]byte("{}"))
	})}
	go srv.Serve(&cutFirst{Listener: ln})
	defer srv.Close()
	c := Socket(dir)
	c.waits = true
	err = c.Post("/api/post", map[string]string{"text": strings.Repeat("x", 1<<20)}, nil)
	if err == nil || !strings.Contains(err.Error(), "may have been done") || writes.Load() != 0 {
		t.Errorf("a write cut half sent: %v, sent again %d time(s)", err, writes.Load())
	}
}

// An event whose line is longer than a scanner takes by default (a message near the 64 KB an entry may hold) is heard:
// the watch ended on it, asked again from the same place and got the same line, deaf to all that came after.
func TestWatchHearsALongEvent(t *testing.T) {
	dir, err := os.MkdirTemp("", "crew") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`data: {"pos":2,"kind":"msg","body":{"text":"` + strings.Repeat("x", 100<<10) + "\"}}\n\n"))
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})}
	go srv.Serve(ln)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got, ended := make(chan store.View, 1), make(chan error, 1)
	go func() {
		_, err := Socket(dir).Watch(ctx, store.Filter{For: "eva", Session: 1}, 1, func(v store.View) { got <- v })
		ended <- err
	}()
	select {
	case v := <-got:
		if v.Pos != 2 || len(v.Body) < 100<<10 {
			t.Errorf("heard %d, %d bytes", v.Pos, len(v.Body))
		}
	case err := <-ended:
		t.Fatalf("the watch ended on a long event: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("a long event is not heard")
	}
}

// A managed daemon that takes connections and answers none is waited for as long as one that is down, not a second more
// for each time it was asked.
func TestAHungDaemonIsWaitedForByTheClock(t *testing.T) {
	defer func(w time.Duration) { ManagedWait = w }(ManagedWait)
	ManagedWait = 200 * time.Millisecond
	dir, err := os.MkdirTemp("", "crew") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "managed"), []byte("start it"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	start := time.Now()
	if _, err := Dial(dir); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

// A daemon that holds the folder and does not answer is waited for as long as the refusal says, not a pause between
// two starts more: with 30 s to wait it was 51.
func TestADaemonThatHoldsTheFolderIsWaitedForByTheClock(t *testing.T) {
	defer func(w time.Duration) { startWait = w }(startWait)
	startWait = 2600 * time.Millisecond // a start at 2.25 s, whose pause is 2.4 s
	t.Setenv("CLIENT_TEST_HELD", "1")
	dir, err := os.MkdirTemp("", "crew")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	start := time.Now()
	if _, err := Dial(dir); err == nil || !strings.Contains(err.Error(), "did not answer in 2.6s") || time.Since(start) > 3600*time.Millisecond {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

// A watch from a Monitor runs under shells: its session is the process past them.
func TestSessionPIDSkipsShells(t *testing.T) {
	tree := map[int]struct {
		ppid int
		name string
	}{40: {30, "/bin/zsh"}, 30: {20, "-zsh"}, 20: {10, "claude"}, 10: {1, "launchd"}}
	parent := func(pid int) (int, string, bool) { p, ok := tree[pid]; return p.ppid, p.name, ok }
	if got := SessionPID(40, parent); got != 20 {
		t.Fatalf("session %d, want 20: the shells are skipped, claude is not", got)
	}
	if got := SessionPID(20, parent); got != 20 {
		t.Fatalf("session %d, want 20: no shell between", got)
	}
	if got := SessionPID(99, parent); got != 99 {
		t.Fatalf("session %d, want 99: an unknown parent stays as given", got)
	}
}

// A daemon that restarts closes the connection a client keeps for its next call. A write that takes it up at that moment
// never left: it goes to the daemon that is back, once, and nobody is told it may have been done.
func TestAWriteNotSentGoesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, writes := Later(t.TempDir()), 0
		var daemon net.Conn // its end of the last connection
		c.hc = &http.Client{Transport: &http.Transport{Dial: func(string, string) (net.Conn, error) {
			here, there := net.Pipe()
			daemon = there
			go func() {
				for in := bufio.NewReader(there); ; {
					r, err := http.ReadRequest(in)
					if err != nil {
						return
					}
					io.Copy(io.Discard, r.Body)
					if r.Method == http.MethodPost {
						writes++
					}
					io.WriteString(there, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
				}
			}()
			return here, nil
		}}}
		defer c.hc.CloseIdleConnections()
		if !c.Alive() {
			t.Fatal("no daemon")
		}
		synctest.Wait() // the connection is kept
		closed := false
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
			if i.Reused && !closed {
				closed = true
				daemon.Close()
				synctest.Wait()
			}
		}})
		if err := c.do(ctx, http.MethodPost, "/api/write", struct{}{}, nil); err != nil || !closed || writes != 1 {
			t.Errorf("closed under it: %v, written %d times: %v", closed, writes, err)
		}
	})
}

// Codex runs its commands in a sandbox that closes the daemon's socket to them: crew started a daemon it could not, and
// told of its log, or waited for the managed one for 20 s and said it was down.
func TestASandboxClosesTheSocket(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("no file mode closes a socket here")
	}
	dir, err := os.MkdirTemp("", "crew") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "crew.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	os.Chmod(filepath.Join(dir, "crew.sock"), 0)
	os.WriteFile(filepath.Join(dir, "managed"), []byte("start it"), 0o600)
	start := time.Now()
	if _, err := Dial(dir); err == nil || !strings.Contains(err.Error(), "run crew outside it") || time.Since(start) > 3*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}
