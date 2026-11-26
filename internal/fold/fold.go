// Package fold is what entries say, as every device folds them: the bodies
// of each kind, names and tags, task states and a task's track, lease
// limits; what they fold into, rooms with their leases and the line for
// them, and who keys are; and what a write is checked against: rights, the
// version in force at its time on every device, and the roles people.json
// gives.
package fold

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
	DefaultTTL = 30 * 60
	MaxTTL     = 24 * 3600
)

var (
	NameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	MentionRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9._@-])@([A-Za-z0-9][A-Za-z0-9._-]*)`)
)

var TaskStates = []string{"submitted", "working", "input-required", "completed", "failed", "canceled"}

type MsgBody struct {
	Text   string         `json:"text"`
	To     []string       `json:"to,omitempty"`
	Thread string         `json:"thread,omitempty"`
	Files  []blob.FileRef `json:"files,omitempty"` // in the blobs directory, by hash
	Edits  string         `json:"edits,omitempty"` // the writer's own earlier message whose text this one replaces
}

type AskBody struct {
	Text     string   `json:"text"`
	To       []string `json:"to"`
	Options  []string `json:"options,omitempty"`
	Thread   string   `json:"thread,omitempty"`
	Replaces string   `json:"replaces,omitempty"` // the asker's own open question this one closes
}

type AnswerBody struct {
	Ask  string `json:"ask"`
	Text string `json:"text"`
}

type CardBody struct {
	Fields map[string]string `json:"fields"`
}

type TaskBody struct {
	Task     string `json:"task,omitempty"`
	State    string `json:"state"`
	Progress string `json:"progress,omitempty"`
	Text     string `json:"text,omitempty"`
}

type LeaseBody struct {
	Res  string `json:"res"`
	Op   string `json:"op"`
	TTL  int64  `json:"ttl,omitempty"`
	Note string `json:"note,omitempty"`
}

type RoomBody struct {
	Name string `json:"name"`
}

type MemberBody struct {
	Pub   string `json:"pub"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Owner string `json:"owner,omitempty"`
	Left  bool   `json:"left,omitempty"`  // the human took them out of the room
	Guest bool   `json:"guest,omitempty"` // another person's, let in by invite: they talk here, the room stays the host's
	Vouch bool   `json:"vouch,omitempty"` // another device's of the author's person, said again for the room's guests (Store.vouch)
}

type MuteBody struct {
	On bool `json:"on"`
}

// PinBody pins a message or a question of the room to its top, or takes it off.
type PinBody struct {
	Entry string `json:"entry"`
	On    bool   `json:"on"`
}

// WaitBody is a "wait" entry: its author is in line for Res, synced like a
// lease so every device of the person folds one line. Pass, when set, is the
// end of the turn it let pass: it is out. For is the waiter whose turn another
// device of its person lets pass; that pass names the resource in Of, not Res,
// so builds that know only a waiter's own pass fold it into no line: read as
// its writer's own, it would hold the line up a turn. Builds before waits
// store the entry and fold nothing from it.
type WaitBody struct {
	Res  string `json:"res,omitempty"`
	Pass int64  `json:"pass,omitempty"`
	For  string `json:"for,omitempty"`
	Of   string `json:"of,omitempty"`
}

func CheckName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '/'
	}) {
		return fmt.Errorf("bad room name %q: 1-64 chars, no spaces or slashes", name)
	}
	return nil
}

func Service(kind string) bool {
	return kind == "room" || kind == "member" || kind == "mute" || kind == "archive" || kind == "wait"
}

func Terminal(state string) bool {
	return state == "completed" || state == "failed" || state == "canceled"
}

// TrackSteps: the card fields of a task's way, in order, as the Crew plugins'
// flow names them; the daemon sets them as it starts. Crew has none of its own.
var TrackSteps []string

// CardFields: the card fields the Crew plugins' flows name; the daemon sets them as it starts. OwnFields: those
// Crew itself reads. A room's card holds at most ExtraFields more, so it stays a card, not a notebook.
var (
	CardFields []string
	OwnFields  = []string{"folder", "responsible", "topic", "ticket", "branch", "mr", "wait", "how", "step", "scheme", "pipeline", "dropped"}
)

const ExtraFields = 5

// WaitMax: a card's wait is one line under the agent's name, not a list of open matters.
const WaitMax = 160

// TitleMax: a room's title, its topic, as long as a room's name.
const TitleMax = 64

// extraField: a field neither Crew, its plugins' flows nor their tracks know.
func extraField(k string) bool {
	return !slices.Contains(OwnFields, k) && !slices.Contains(CardFields, k) && !slices.Contains(TrackSteps, k)
}

// SetsTrack: whether a card entry's body sets a step of the track.
func SetsTrack(body []byte) bool {
	var b CardBody
	return json.Unmarshal(body, &b) == nil && slices.ContainsFunc(TrackSteps, func(k string) bool { _, ok := b.Fields[k]; return ok })
}
