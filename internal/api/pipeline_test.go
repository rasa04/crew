package api

import (
	"testing"

	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/store/storetest"
)

// A plugin's pipeline rooms are set up once; a room set up already, or
// changed since, is left as it is.
func TestSetUpPipeline(t *testing.T) {
	s := storetest.Open(t, t.TempDir())
	f := flow.Flow{Pipeline: []flow.Pipe{{Room: "e2e", Step: "e2e", Topic: "e2e-прогоны", Responsible: "tester"}}}
	setUpPipeline(s, f)
	if s.Card("e2e", "step") != "e2e" || s.Card("e2e", "topic") != "e2e-прогоны" || s.Card("e2e", "responsible") != "tester" {
		t.Fatalf("card: %q %q %q", s.Card("e2e", "step"), s.Card("e2e", "topic"), s.Card("e2e", "responsible"))
	}
	f.Pipeline[0].Topic = "другое"
	setUpPipeline(s, f)
	if s.Card("e2e", "topic") != "e2e-прогоны" {
		t.Error("a room set up already was changed")
	}
}
