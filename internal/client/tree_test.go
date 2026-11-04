package client

import (
	"strings"
	"testing"

	"github.com/rasa04/crew/internal/store"
)

// The tree holds rooms as their folders do; a branch shows the rooms over a room and all under it, put away ones too.
func TestTreeText(t *testing.T) {
	rooms := []store.RoomInfo{
		{Name: "epic", Topic: "The epic"},
		{Name: "T-1", Folder: "epic", Topic: "Step 1", Responsible: "kay", Wait: "rasa: a flag\nmore"},
		{Name: "T-2", Folder: "epic", Archived: true},
		{Name: "S-1", Folder: "epic/stages"},
		{Name: "loose"},
	}
	whole, _ := TreeText(rooms, "")
	want := "epic — The epic\n  T-1 — Step 1 [kay; waits: rasa: a flag]\n  epic/stages/\n    S-1\nloose\n"
	if whole != want {
		t.Errorf("whole tree:\n%s\nwant:\n%s", whole, want)
	}
	branch, _ := TreeText(rooms, "T-2")
	if branch != "epic — The epic\n  T-2 [put away]\n" {
		t.Errorf("branch:\n%s", branch)
	}
	if _, err := TreeText(rooms, "nope"); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("an unknown room: %v", err)
	}
}
