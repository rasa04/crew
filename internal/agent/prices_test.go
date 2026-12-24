package agent

import (
	"io"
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
	pricesAt(t, srv.URL)
	for _, have := range []bool{false, true} {
		t.Setenv("CREW_HOME", t.TempDir())
		if have {
			tableOf(`{"m":{"input_cost_per_token":1}}`, 72*time.Hour)
		}
		asked.Store(0)
		prices.tried, prices.read, prices.rates = time.Time{}, time.Time{}, nil
		for range 5 {
			fetchedPrices()
		}
		if n := asked.Load(); n != 1 {
			t.Errorf("with a table %v: fetched %d times, want once", have, n)
		}
	}
}

// pricesAt fetches the table from url for a test.
func pricesAt(t *testing.T, url string) {
	was := pricesURL
	pricesURL = url
	t.Cleanup(func() { pricesURL = was })
}

// tableOf puts a table in the Crew home, so long ago.
func tableOf(text string, ago time.Duration) {
	at := time.Now().Add(-ago)
	os.WriteFile(pricesPath(), []byte(text), 0o600)
	os.Chtimes(pricesPath(), at, at)
}

// fetchedPrices: the table once the fetch it starts, if any, is over.
func fetchedPrices() map[string]Rate {
	priceTable()
	for {
		prices.Lock()
		busy := prices.fetching
		prices.Unlock()
		if !busy {
			return priceTable()
		}
		time.Sleep(time.Millisecond)
	}
}

// What the site answers in place of the table leaves the table it had; a table damaged on the disk is fetched again
// at once, not a day later.
func TestPricesKeepTheTableOverGarbage(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer) }))
	defer srv.Close()
	pricesAt(t, srv.URL)
	const good = `{"sample_spec":{"input_cost_per_token":"text"},"m":{"input_cost_per_token":1,"provider_specific_entry":"text"}}`
	for _, c := range []struct {
		had    string
		ago    time.Duration
		answer string
	}{
		{good, 72 * time.Hour, `{"message":"try later"}`}, {good, 72 * time.Hour, `<html>`}, {good, 72 * time.Hour, `{}`},
		{good, 72 * time.Hour, `{"m":{"input_cost_per_token":"free"}}`}, {good, 72 * time.Hour, good[:40]}, {good[:40], 0, good},
	} {
		t.Setenv("CREW_HOME", t.TempDir())
		tableOf(c.had, c.ago)
		prices.tried, prices.read, prices.rates, answer = time.Time{}, time.Time{}, nil, c.answer
		if m := fetchedPrices(); len(m) != 1 || m["m"].In != 1 {
			t.Errorf("had %s, the site said %s: %v", c.had, c.answer, m)
		}
	}
}

// Past the prompt a model's table entry names, all of a reply goes at the higher price; the entry's fields stand in no
// order.
func TestPricesOfALongPrompt(t *testing.T) {
	m := parsePrices([]byte(`{"haiku":{"output_cost_per_token_above_100k_tokens":2.5e-6,"input_cost_per_token":1e-7,"output_cost_per_token":5e-7,
		"input_cost_per_token_above_100k_tokens":5e-7,"cache_creation_input_token_cost_above_1hr_above_100k_tokens":1e-6,"cache_creation_input_token_cost_above_1hr":2e-7,
		"cache_read_input_token_cost":1e-8,"cache_read_input_token_cost_above_100k_tokens":5e-8,"max_tokens":"LEGACY"},"opus":{"input_cost_per_token":1}}`))
	var u tokenUsage
	u.Input, u.Write, u.Creation.H1, u.Read, u.Out = 10_000, 20_000, 20_000, 70_000, 100_000
	if got, want := usd(m["haiku"], u), 10_000*1e-7+20_000*2e-7+70_000*1e-8+100_000*5e-7; math.Abs(got-want) > 1e-9 {
		t.Errorf("a prompt of 100k: %v, want %v", got, want)
	}
	u.Read++
	if got, want := usd(m["haiku"], u), 10_000*5e-7+20_000*1e-6+70_001*5e-8+100_000*2.5e-6; math.Abs(got-want) > 1e-9 {
		t.Errorf("a prompt past 100k: %v, want %v", got, want)
	}
	if got := usd(m["opus"], tokenUsage{Input: 200_000}); got != 200_000 {
		t.Errorf("a model of one price: %v", got)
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
