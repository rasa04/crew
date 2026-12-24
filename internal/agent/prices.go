package agent

import (
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

// What a model's tokens cost, by its name, from LiteLLM's public table of models — Anthropic's, OpenAI's and the
// rest, the cache's reads and writes too. It is fetched in the background once a day into the Crew home and read
// from there; with no table yet, or a model the table has not, nothing is priced, and the page says so.
var pricesURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

const pricesEvery = 24 * time.Hour

// pricesRetry: how long after a fetch that failed the next one is tried; the page asks for the counts every few seconds.
const pricesRetry = time.Hour

// Rate: dollars per token.
type Rate struct {
	In      float64 `json:"input_cost_per_token"`
	Out     float64 `json:"output_cost_per_token"`
	Read    float64 `json:"cache_read_input_token_cost"`
	Write   float64 `json:"cache_creation_input_token_cost"`
	Write1h float64 `json:"cache_creation_input_token_cost_above_1hr"`
	Times   struct {
		Fast float64 `json:"fast"`
	} `json:"provider_specific_entry"`
	over int64 // a prompt of more tokens than this goes at long, 0: none does
	long *Rate
}

var prices struct {
	sync.Mutex
	rates    map[string]Rate
	read     time.Time // the file's time as last read
	tried    time.Time // when a fetch last began
	fetching bool
}

func pricesPath() string { return filepath.Join(platform.Home(), "prices.json") }

// testRates: the table a test prices by; a test neither reads the Crew home's nor fetches one.
var testRates map[string]Rate

// rates gives the table as the file holds it, and starts a fetch when it is a day old or missing.
func rates() map[string]Rate {
	if testing.Testing() {
		return testRates
	}
	return priceTable()
}

func priceTable() map[string]Rate {
	prices.Lock()
	defer prices.Unlock()
	fi, err := os.Stat(pricesPath())
	if err == nil && !fi.ModTime().Equal(prices.read) {
		if b, err := os.ReadFile(pricesPath()); err == nil {
			if m := parsePrices(b); m != nil {
				prices.rates, prices.read = m, fi.ModTime()
			}
		}
	}
	if (err != nil || prices.rates == nil || time.Since(fi.ModTime()) > pricesEvery) && !prices.fetching && time.Since(prices.tried) > pricesRetry {
		prices.fetching, prices.tried = true, time.Now()
		go fetchPrices()
	}
	return prices.rates
}

// parsePrices: the models of a table that have a price, nil for what is no table. One model at a time: an entry of
// another shape (its sample_spec) spoils no other, nor a field of another shape the model's price.
func parsePrices(b []byte) map[string]Rate {
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil || raw == nil {
		return nil
	}
	m := map[string]Rate{}
	for k, v := range raw {
		var r Rate
		if json.Unmarshal(v, &r); r.In == 0 && r.Out == 0 {
			continue
		}
		var fields map[string]json.RawMessage
		json.Unmarshal(v, &fields)
		for f, x := range fields {
			if at := longPrompt.FindStringSubmatch(f); at != nil {
				fields[at[1]] = x
				kilo, _ := strconv.ParseInt(at[2], 10, 64)
				r.over = kilo * 1000
			}
		}
		if r.over > 0 {
			long := r
			b, _ := json.Marshal(fields)
			json.Unmarshal(b, &long)
			r.long = &long
		}
		m[k] = r
	}
	return m
}

// longPrompt: a price's name for a prompt past so many tokens.
var longPrompt = regexp.MustCompile(`^(.+)_above_(\d+)k_tokens$`)

func fetchPrices() {
	defer func() { prices.Lock(); prices.fetching = false; prices.Unlock() }()
	c := http.Client{Timeout: 30 * time.Second}
	resp, err := c.Get(pricesURL)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil || resp.StatusCode != http.StatusOK || len(parsePrices(b)) == 0 {
		return
	}
	tmp := pricesPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		platform.Replace(tmp, pricesPath())
	}
}

var dated = regexp.MustCompile(`-\d{8}$`)

// rateOf finds a model's rate: its name as it is, without a date at its end, or with its provider before it.
func rateOf(m map[string]Rate, model string) (Rate, bool) {
	model = strings.TrimSuffix(model, "[1m]")
	if model == "" || m == nil {
		return Rate{}, false
	}
	for _, n := range []string{model, dated.ReplaceAllString(model, "")} {
		for _, k := range []string{n, "anthropic/" + n, "openai/" + n} {
			if r, ok := m[k]; ok {
				return r, true
			}
		}
	}
	best, found := "", Rate{}
	for k, r := range m { // a name the table writes with its date, not another version's: the first such, the same each time
		if strings.HasPrefix(k, model) && dated.ReplaceAllString(k, "") == model && (best == "" || k < best) {
			best, found = k, r
		}
	}
	return found, best != ""
}

// searchUSD: what Anthropic takes for one web search, whatever the model.
const searchUSD = 0.01

// usd: what one reply cost. What the table does not say of a model is taken as Anthropic has it for the rest: a cache
// read a tenth of input, a write 1.25 of it, one kept an hour twice, fast mode twice the price.
func usd(r Rate, u tokenUsage) float64 {
	if r.long != nil && u.Input+u.Write+u.Read > r.over {
		r = *r.long
	}
	w1h := u.Creation.H1
	sum := float64(u.Input)*r.In + float64(u.Write-w1h)*cmp.Or(r.Write, 1.25*r.In) + float64(w1h)*cmp.Or(r.Write1h, 2*r.In) +
		float64(u.Read)*cmp.Or(r.Read, r.In/10) + float64(u.Out)*r.Out
	if u.Fast {
		sum *= cmp.Or(r.Times.Fast, 2)
	}
	return sum + float64(u.Tools.Search)*searchUSD
}
