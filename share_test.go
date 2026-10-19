package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// shareLink shares the room and gives its link, on the address the test listens at.
func shareLink(t *testing.T, d *daemon, c *client, room string) string {
	t.Helper()
	var out struct{ Urls []string }
	if err := c.post("/api/share", map[string]any{"room": room}, &out); err != nil || len(out.Urls) == 0 {
		t.Fatalf("share: %v %v", err, out.Urls)
	}
	return "http://" + d.shareAddr + "/s/" + out.Urls[0][strings.LastIndex(out.Urls[0], "/")+1:]
}

func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRevokedLinkEndsItsStream(t *testing.T) {
	t.Setenv("VECHE_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	c.write("", "open", "msg", msgBody{Text: "before"})
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(shareLink(t, d, c, "open") + "/api/watch")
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

func TestShareLinkServesItsRoomsFiles(t *testing.T) {
	t.Setenv("VECHE_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	open, err := attach(c.dir, []string{writeTemp(t, "shot.png", "open pixels")})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := attach(c.dir, []string{writeTemp(t, "plan.png", "secret pixels")})
	if err != nil {
		t.Fatal(err)
	}
	c.write("", "open", "msg", msgBody{Files: open})
	c.write("", "secret", "msg", msgBody{Files: secret})
	base := shareLink(t, d, c, "open")
	get := func(f fileRef) (int, string) { return httpGet(t, base+"/api/blob/"+blobFile(f.Sha, f.Name)) }
	if code, body := get(open[0]); code != 200 || body != "open pixels" {
		t.Fatalf("the room's own file: %d %q", code, body)
	}
	if code, _ := get(secret[0]); code != 404 {
		t.Fatalf("another room's file answered %d", code)
	}
}

func TestShareLinkShowsItsRoomsPeople(t *testing.T) {
	t.Setenv("VECHE_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	d.store.Join("inside")
	d.store.Join("outside")
	c.write("inside", "open", "msg", msgBody{Text: "here"})
	c.write("outside", "secret", "msg", msgBody{Text: "there"})
	d.busy.set("inside", time.Minute)
	d.busy.set("outside", time.Minute)
	pic, err := attach(c.dir, []string{writeTemp(t, "face.png", "face pixels")})
	if err != nil {
		t.Fatal(err)
	}
	file, name := blobFile(pic[0].Sha, pic[0].Name), "Внутри"
	setPerson(c.dir, "inside", &file, &name, nil, nil)
	setPerson(c.dir, "outside", nil, &name, nil, nil)
	base := shareLink(t, d, c, "open")
	get := func(path string) (int, string) { return httpGet(t, base+path) }
	if _, body := get("/api/busy"); !strings.Contains(body, `"inside"`) || strings.Contains(body, "outside") {
		t.Errorf("busy: %s", body)
	}
	if _, body := get("/api/people"); !strings.Contains(body, "Внутри") || strings.Contains(body, "outside") {
		t.Errorf("people: %s", body)
	}
	if code, body := get("/api/blob/" + file); code != 200 || body != "face pixels" {
		t.Errorf("a member's avatar: %d %q", code, body)
	}
}

func TestShareHostsDropAddressesThatDoNotAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	for _, h := range shareHosts(addr) {
		if c, err := net.Dial("tcp", strings.TrimPrefix(h, "http://")); err != nil {
			t.Errorf("%s offered but does not answer: %v", h, err)
		} else {
			c.Close()
		}
	}
	ln.Close()
	if hs := shareHosts(addr); len(hs) != 1 || !strings.Contains(hs[0], "localhost") && !strings.Contains(hs[0], "[::]") {
		t.Errorf("nothing listens, got %v", hs)
	}
}

// A guest's live feed is the room as its page shows it: no member, mute or
// archive bookkeeping, which names every key ever in the room and its owner.
func TestShareWatchHasNoBookkeeping(t *testing.T) {
	t.Setenv("VECHE_SHARE_ADDR", "127.0.0.1:0")
	d, c := startTest(t)
	d.store.Join("kicked")
	c.write("kicked", "open", "msg", msgBody{Text: "x"})
	d.store.Leave("open", "kicked")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(shareLink(t, d, c, "open") + "/api/watch?after=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	var kinds []string
	for line := ""; line != ": ok\n"; {
		if line, err = br.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var v View
			json.Unmarshal([]byte(data), &v)
			kinds = append(kinds, v.Kind)
		}
	}
	if strings.Join(kinds, " ") != "msg" {
		t.Fatalf("the guest got %v, want the message alone", kinds)
	}
}
