package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMcpServers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"attachment","attachment":{"type":"deferred_tools_delta","addedNames":["Read","mcp__beholder__call_tool","mcp__beholder__tool_info","mcp__claude_ai_Gmail__authenticate","mcp__claude_ai_Gmail__complete_authentication","mcp__old__x"]}}`,
		`{"type":"user","message":{"role":"user","content":"deferred_tools_delta is only words here"}}`,
		`{"type":"attachment","attachment":{"type":"deferred_tools_delta","addedNames":[],"removedNames":["mcp__old__x"],"pendingMcpServers":[],"needsAuthMcpServers":["plugin:eng:github"],"failedMcpServers":[{"name":"plugin:data:definite","errorCode":"ENDPOINT_NOT_FOUND","error":"not found"}]}}`,
	}
	os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	want := []McpServer{
		{Name: "beholder", State: "ready", Tools: 2},
		{Name: "claude_ai_Gmail", State: "auth"}, // its sign-in tools alone
		{Name: "plugin:data:definite", State: "failed", Error: "not found"},
		{Name: "plugin:eng:github", State: "auth"},
	}
	if got := McpServers(p); !reflect.DeepEqual(got, want) { // a server gone from the tools goes from the list
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got := McpServers(filepath.Join(t.TempDir(), "none.jsonl")); got == nil || len(got) != 0 {
		t.Errorf("no transcript: %v", got)
	}
}
