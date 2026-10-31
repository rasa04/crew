package agent

// The MCP servers a session has, as its transcript says: Claude Code writes
// each change of the tools the model may call (deferred_tools_delta), and
// with it, where it knows, which servers wait for a sign-in or failed. A
// server whose only tools are authenticate and complete_authentication waits
// for a sign-in too.

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// McpServer: a server and how it stands: ready with its tools, auth (waits
// for a sign-in), pending (connecting), failed (with the error).
type McpServer struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Tools int    `json:"tools,omitempty"`
	Error string `json:"error,omitempty"`
}

var mcpSeen struct { // the last read, again while the transcript has not changed: one is tens of megabytes
	sync.Mutex
	path string
	size int64
	mod  time.Time
	out  []McpServer
}

// PathOf: the transcript name's mod last reported.
func (b *Busy) PathOf(name string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.paths[name]
}

func McpServers(path string) []McpServer {
	fi, err := os.Stat(path)
	if err != nil {
		return []McpServer{}
	}
	mcpSeen.Lock()
	defer mcpSeen.Unlock()
	if mcpSeen.path == path && mcpSeen.size == fi.Size() && mcpSeen.mod.Equal(fi.ModTime()) {
		return mcpSeen.out
	}
	f, err := os.Open(path)
	if err != nil {
		return []McpServer{}
	}
	defer f.Close()
	tools := map[string]bool{}
	var pending, auth []string
	var failed []McpServer
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20) // a line holds a whole request at times
	for sc.Scan() {
		if !bytes.Contains(sc.Bytes(), []byte(`"deferred_tools_delta"`)) {
			continue
		}
		var r struct {
			Attachment struct {
				Type                                   string
				AddedNames, ReaddedNames, RemovedNames []string
				PendingMcpServers, NeedsAuthMcpServers *[]string // the whole list each time, where the session knows it
				FailedMcpServers                       *[]struct{ Name, Error string }
			}
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Attachment.Type != "deferred_tools_delta" {
			continue
		}
		a := r.Attachment
		for _, n := range append(a.AddedNames, a.ReaddedNames...) {
			tools[n] = true
		}
		for _, n := range a.RemovedNames {
			delete(tools, n)
		}
		if a.PendingMcpServers != nil {
			pending = *a.PendingMcpServers
		}
		if a.NeedsAuthMcpServers != nil {
			auth = *a.NeedsAuthMcpServers
		}
		if a.FailedMcpServers != nil {
			failed = failed[:0]
			for _, x := range *a.FailedMcpServers {
				failed = append(failed, McpServer{Name: x.Name, State: "failed", Error: x.Error})
			}
		}
	}
	by := map[string][]string{}
	for t := range tools {
		if s, tool, ok := strings.Cut(strings.TrimPrefix(t, "mcp__"), "__"); ok && strings.HasPrefix(t, "mcp__") {
			by[s] = append(by[s], tool)
		}
	}
	out := []McpServer{}
	for _, s := range slices.Sorted(maps.Keys(by)) {
		if !slices.ContainsFunc(by[s], func(t string) bool { return t != "authenticate" && t != "complete_authentication" }) {
			out = append(out, McpServer{Name: s, State: "auth"})
		} else {
			out = append(out, McpServer{Name: s, State: "ready", Tools: len(by[s])})
		}
	}
	for _, n := range pending {
		out = append(out, McpServer{Name: n, State: "pending"})
	}
	for _, n := range auth {
		out = append(out, McpServer{Name: n, State: "auth"})
	}
	out = append(out, failed...)
	slices.SortStableFunc(out, func(a, b McpServer) int { return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	mcpSeen.path, mcpSeen.size, mcpSeen.mod, mcpSeen.out = path, fi.Size(), fi.ModTime(), out
	return out
}
