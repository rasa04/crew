package main

// What entries say, as every device folds them: the bodies of each kind,
// names and tags, task states and a task's track, lease limits.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rasa04/crew/internal/blob"
)

const (
	defaultTTL = 30 * 60
	maxTTL     = 24 * 3600
)

var (
	nameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	mentionRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9._@-])@([A-Za-z0-9][A-Za-z0-9._-]*)`)
)

var taskStates = []string{"submitted", "working", "input-required", "completed", "failed", "canceled"}

type msgBody struct {
	Text   string         `json:"text"`
	To     []string       `json:"to,omitempty"`
	Thread string         `json:"thread,omitempty"`
	Files  []blob.FileRef `json:"files,omitempty"` // in the blobs directory, by hash
}

type askBody struct {
	Text     string   `json:"text"`
	To       []string `json:"to"`
	Options  []string `json:"options,omitempty"`
	Thread   string   `json:"thread,omitempty"`
	Replaces string   `json:"replaces,omitempty"` // the asker's own open question this one closes
}

type answerBody struct {
	Ask  string `json:"ask"`
	Text string `json:"text"`
}

type cardBody struct {
	Fields map[string]string `json:"fields"`
}

type taskBody struct {
	Task     string `json:"task,omitempty"`
	State    string `json:"state"`
	Progress string `json:"progress,omitempty"`
	Text     string `json:"text,omitempty"`
}

type leaseBody struct {
	Res  string `json:"res"`
	Op   string `json:"op"`
	TTL  int64  `json:"ttl,omitempty"`
	Note string `json:"note,omitempty"`
}

type roomBody struct {
	Name string `json:"name"`
}

type memberBody struct {
	Pub   string `json:"pub"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Owner string `json:"owner,omitempty"`
	Left  bool   `json:"left,omitempty"`  // the human took them out of the room
	Guest bool   `json:"guest,omitempty"` // another person's, let in by invite: they talk here, the room stays the host's
}

type muteBody struct {
	On bool `json:"on"`
}

// waitBody is a "wait" entry: its author is in line for Res, synced like a
// lease so every device of the person folds one line. Pass, when set, is the
// end of the turn it let pass: it is out. For is the waiter whose turn another
// device of its person lets pass; that pass names the resource in Of, not Res,
// so builds that know only a waiter's own pass fold it into no line: read as
// its writer's own, it would hold the line up a turn. Builds before waits
// store the entry and fold nothing from it.
type waitBody struct {
	Res  string `json:"res,omitempty"`
	Pass int64  `json:"pass,omitempty"`
	For  string `json:"for,omitempty"`
	Of   string `json:"of,omitempty"`
}

func checkRoomName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '/'
	}) {
		return fmt.Errorf("bad room name %q: 1-64 chars, no spaces or slashes", name)
	}
	return nil
}

func service(kind string) bool {
	return kind == "room" || kind == "member" || kind == "mute" || kind == "archive" || kind == "wait"
}

func terminal(state string) bool {
	return state == "completed" || state == "failed" || state == "canceled"
}

// trackSteps: the card fields of a task's way, in order: waiting to be taken
// up, the work itself, the AI audit, the build on a stand, e2e, the human's
// audit and QA (side by side), shipping, the days it settles on production,
// and accepted.
var trackSteps = []string{"todo", "work", "ai", "build", "e2e", "audit", "qa", "ship", "prod", "accepted"}

// setsTrack: whether a card entry's body sets a step of the track.
func setsTrack(body []byte) bool {
	var b cardBody
	return json.Unmarshal(body, &b) == nil && slices.ContainsFunc(trackSteps, func(k string) bool { _, ok := b.Fields[k]; return ok })
}
