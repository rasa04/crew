package agent

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// A table that cannot be fetched is asked for again in an hour, not at every look of the page: with a table days
// old, or none at all.
func TestPricesFetchFailedWaits(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Error(w, "no", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	was := pricesURL
	pricesURL = srv.URL
	defer func() { pricesURL = was }()
	for _, have := range []bool{false, true} {
		t.Setenv("CREW_HOME", t.TempDir())
		if have {
			old := time.Now().Add(-72 * time.Hour)
			os.WriteFile(pricesPath(), []byte(`{"m":{"input_cost_per_token":1}}`), 0o600)
			os.Chtimes(pricesPath(), old, old)
		}
		asked.Store(0)
		prices.tried, prices.read, prices.rates = time.Time{}, time.Time{}, nil
		for range 5 {
			priceTable()
			for busy := true; busy; time.Sleep(time.Millisecond) {
				prices.Lock()
				busy = prices.fetching
				prices.Unlock()
			}
		}
		if n := asked.Load(); n != 1 {
			t.Errorf("with a table %v: fetched %d times, want once", have, n)
		}
	}
}

// A model is found by its name, without its date, or with its provider before it; a cache write kept an hour has
// its own price, else twice input.
func TestPrices(t *testing.T) {
	m := map[string]Rate{
		"claude-opus-4-5":         {In: 5e-6, Out: 25e-6, Read: 0.5e-6, Write: 6.25e-6, Write1h: 10e-6},
		"openai/gpt-5-codex":      {In: 1.25e-6, Out: 10e-6, Read: 0.125e-6},
		"claude-haiku-4-20250514": {In: 1e-6, Out: 5e-6},
	}
	for _, n := range []string{"claude-opus-4-5", "claude-opus-4-5-20251101", "claude-opus-4-5[1m]", "gpt-5-codex", "claude-haiku-4"} {
		if _, ok := rateOf(m, n); !ok {
			t.Errorf("%s has no rate", n)
		}
	}
	for _, n := range []string{"claude-sonnet-9", "claude-opus-4"} { // the second is another version of one it has
		if r, ok := rateOf(m, n); ok {
			t.Errorf("%s, which the table has not, was priced %v", n, r)
		}
	}
	var u tokenUsage
	u.Input, u.Write, u.Read, u.Out, u.Creation.H1 = 1000, 3000, 100000, 2000, 1000
	r, _ := rateOf(m, "claude-opus-4-5")
	want := 1000*5e-6 + 2000*6.25e-6 + 1000*10e-6 + 100000*0.5e-6 + 2000*25e-6
	if got := usd(r, u); math.Abs(got-want) > 1e-9 {
		t.Errorf("usd %v, want %v", got, want)
	}
	fast := u
	fast.Fast, fast.Tools.Search = true, 3
	if got := usd(r, fast); math.Abs(got-2*want-3*0.01) > 1e-9 {
		t.Errorf("in fast mode, with three searches: %v, want %v", got, 2*want+3*0.01)
	}
	r.Times.Fast = 6
	if got := usd(r, fast); math.Abs(got-6*want-3*0.01) > 1e-9 {
		t.Errorf("fast mode at the table's six times: %v, want %v", got, 6*want+3*0.01)
	}
	if got := usd(Rate{In: 5e-6, Out: 25e-6}, u); math.Abs(got-want) > 1e-9 {
		t.Errorf("a model whose cache prices the table has not: %v, want %v", got, want)
	}
	c, _ := rateOf(m, "gpt-5-codex")
	if got := usd(c, tokenUsage{Write: 10, Creation: struct {
		H1 int64 `json:"ephemeral_1h_input_tokens"`
	}{H1: 10}}); math.Abs(got-10*2*1.25e-6) > 1e-12 {
		t.Errorf("an hour's write with no price of its own: %v", got)
	}
}
