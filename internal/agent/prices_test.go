package agent

import (
	"math"
	"testing"
)

// A model is found by its name, without its date, or with its provider before it; a cache write kept an hour has
// its own price, else twice input.
func TestPrices(t *testing.T) {
	m := map[string]Rate{
		"claude-opus-4-5":    {In: 5e-6, Out: 25e-6, Read: 0.5e-6, Write: 6.25e-6, Write1h: 10e-6},
		"openai/gpt-5-codex": {In: 1.25e-6, Out: 10e-6, Read: 0.125e-6},
	}
	for _, n := range []string{"claude-opus-4-5", "claude-opus-4-5-20251101", "gpt-5-codex"} {
		if _, ok := rateOf(m, n); !ok {
			t.Errorf("%s has no rate", n)
		}
	}
	if _, ok := rateOf(m, "claude-sonnet-9"); ok {
		t.Error("a model the table has not was priced")
	}
	var u tokenUsage
	u.Input, u.Write, u.Read, u.Out, u.Creation.H1 = 1000, 3000, 100000, 2000, 1000
	r, _ := rateOf(m, "claude-opus-4-5")
	want := 1000*5e-6 + 2000*6.25e-6 + 1000*10e-6 + 100000*0.5e-6 + 2000*25e-6
	if got := usd(r, u); math.Abs(got-want) > 1e-9 {
		t.Errorf("usd %v, want %v", got, want)
	}
	c, _ := rateOf(m, "gpt-5-codex")
	if got := usd(c, tokenUsage{Write: 10, Creation: struct {
		H1 int64 `json:"ephemeral_1h_input_tokens"`
	}{H1: 10}}); math.Abs(got-10*2*1.25e-6) > 1e-12 {
		t.Errorf("an hour's write with no price of its own: %v", got)
	}
}
