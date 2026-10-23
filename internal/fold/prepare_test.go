package fold

import "testing"

// A name a letter off another is near it; one that only shares its letters
// is not.
func TestNear(t *testing.T) {
	for a, b := range map[string]bool{"bott": true, "bo": true, "bto": false, "return": false, "rasa": false} {
		if near(a, "bot") != b {
			t.Errorf("near(%q, bot) = %v", a, !b)
		}
	}
}
