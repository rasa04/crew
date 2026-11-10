package fold

import "testing"

// A step's time runs from its taking up: wait and run are one stretch, a new note keeps it, done starts anew.
func TestStepStretch(t *testing.T) {
	if stateWord("wait сборка") != stateWord("run 0/17") || stateWord("run 0/17") != stateWord("run 3/17") {
		t.Error("waiting for a build and running cases are one stretch")
	}
	if stateWord("run 3/17") == stateWord("ok 17/17") || stateWord("fail 2/17") == stateWord("run 2/17") {
		t.Error("an end of the step starts a stretch of its own")
	}
}
