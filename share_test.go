package main

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRevokedLinkEndsItsStream(t *testing.T) {
	t.Setenv("VECHE_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.write("", "open", "msg", msgBody{Text: "before"})
	var out struct{ Urls []string }
	if err := c.post("/api/share", map[string]any{"room": "open"}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	token := out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + d.shareAddr + "/s/" + token + "/api/watch")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	for line := ""; line != ": ok\n"; {
		if line, err = br.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	c.post("/api/share", map[string]any{"room": "open", "stop": true}, nil)
	c.write("", "open", "msg", msgBody{Text: "after revoke"})
	if rest, err := io.ReadAll(br); err != nil || strings.Contains(string(rest), "after revoke") {
		t.Fatalf("the stream went on after revoke: %v %q", err, rest)
	}
}
