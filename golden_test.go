package main

// Behaviour locks: what Crew writes to disk, tells peers, answers over HTTP
// and MCP and prints, checked against the files under testdata (see
// internal/golden).

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/api"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/golden"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store/storetest"
)

// A daemon on the fixture: the JSON the page reads a room and the rooms by,
// and what the commands the Claude mod parses print.
func TestFixtureDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "vf") // short: a unix socket's path is capped
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	golden.CopyFixture(t, dir)
	os.Remove(filepath.Join(dir, "loops.json")) // a loop would run and write
	t.Setenv("CREW_HOME", dir)
	t.Setenv("CREW_UI_ADDR", "127.0.0.1:0")
	t.Setenv("CREW_SHARE_ADDR", "127.0.0.1:0")
	d, err := api.Start(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	c, err := client.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	var api strings.Builder
	var raw json.RawMessage
	if err := c.Get("/api/rooms", &raw); err != nil {
		t.Fatal(err)
	}
	api.WriteString("rooms " + string(raw) + "\n")
	for _, name := range golden.Rooms {
		st, err := c.Room(name, 100)
		if err != nil {
			t.Fatal(err)
		}
		api.WriteString("room " + golden.JSONLine(storetest.Steady(st)) + "\n")
	}
	golden.Check(t, "api.txt", api.String())

	var cli strings.Builder
	down := regexp.MustCompile(`down: [^,;\n]*`) // a dial's error is the network's words
	for _, args := range [][]string{{"rights"}, {"agents"}, {"person", "eva"}, {"person", "alice"}, {"rooms"}, {"peer"}} {
		got, err := stdout(t, func() error { return run(args) })
		if err != nil {
			got += "error: " + err.Error() + "\n"
		}
		cli.WriteString("$ crew " + strings.Join(args, " ") + "\n" + down.ReplaceAllString(got, "down: …"))
	}
	golden.Check(t, "cli.txt", cli.String())
}

// stdout runs f and gives what it printed.
func stdout(t *testing.T, f func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	keep := os.Stdout
	os.Stdout = w
	got := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); got <- b }()
	err = f()
	os.Stdout = keep
	w.Close()
	return string(<-got), err
}

// The MCP handshake and the tools as agents see them, whole.
func TestMCPGolden(t *testing.T) {
	var out bytes.Buffer
	m := &mcpServer{out: &out}
	m.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	m.handle([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	v, _ := json.Marshal(platform.Version())
	golden.Check(t, "mcp.txt", strings.Replace(out.String(), `"version":`+string(v), `"version":"VERSION"`, 1))
}
