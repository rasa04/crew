package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/web"
)

// A browser gets the page and a long JSON answer compressed, and the page not at all when it has this build's;
// a short answer and the stream of events go as they are.
func TestPageAndJSONGoCompressed(t *testing.T) {
	d, c := startTest(t)
	for range 20 {
		if _, err := c.Write("", "r1", "msg", fold.MsgBody{Text: strings.Repeat("the same words ", 10)}); err != nil {
			t.Fatal(err)
		}
	}
	token, _ := uiToken(d.Dir)
	get := func(path string, head ...string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://"+d.uiAddr+path, nil)
		req.AddCookie(&http.Cookie{Name: "crew-" + d.uiAddr[strings.LastIndex(d.uiAddr, ":")+1:], Value: token})
		req.Header.Set("Accept-Encoding", "gzip") // set by hand: the client hands the answer over as it came
		for i := 0; i+1 < len(head); i += 2 {
			req.Header.Set(head[i], head[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	unzip := func(resp *http.Response) []byte {
		t.Helper()
		if enc := resp.Header.Get("Content-Encoding"); enc != "gzip" {
			t.Fatalf("%s: encoding %q", resp.Request.URL.Path, enc)
		}
		z, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(z)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	room := get("/api/room?name=r1")
	if b := unzip(room); bytes.Count(b, []byte(`"kind":"msg"`)) != 20 {
		t.Fatalf("the room unpacked: %d bytes", len(b))
	}
	if short := get("/api/asks"); short.Header.Get("Content-Encoding") != "" {
		t.Fatal("a short answer was compressed")
	}

	page := get("/")
	tag := page.Header.Get("ETag")
	if b := unzip(page); !bytes.Equal(b, web.Page) || tag == "" {
		t.Fatalf("the page: %d bytes of %d, tag %q", len(b), len(web.Page), tag)
	}
	if again := get("/", "If-None-Match", tag); again.StatusCode != http.StatusNotModified {
		t.Fatalf("the page asked again: %d", again.StatusCode)
	}

	watch := get("/api/watch?name=alice")
	if line, err := bufio.NewReader(watch.Body).ReadString('\n'); err != nil || line != ": ok\n" || watch.Header.Get("Content-Encoding") != "" {
		t.Fatalf("the stream's first line: %q %v, encoding %q", line, err, watch.Header.Get("Content-Encoding"))
	}
}
