package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
			var raw map[string]json.RawMessage
			if json.Unmarshal(b, &raw) == nil {
				m := map[string]Rate{}
				for k, v := range raw { // one model at a time: an entry of another shape (its sample_spec) spoils no other
					var r Rate
					if json.Unmarshal(v, &r) == nil {
						m[k] = r
					}
				}
				prices.rates, prices.read = m, fi.ModTime()
			}
		}
	}
	if (err != nil || time.Since(fi.ModTime()) > pricesEvery) && !prices.fetching && time.Since(prices.tried) > pricesRetry {
		prices.fetching, prices.tried = true, time.Now()
		go fetchPrices()
	}
	return prices.rates
}

func fetchPrices() {
	defer func() { prices.Lock(); prices.fetching = false; prices.Unlock() }()
	c := http.Client{Timeout: 30 * time.Second}
	resp, err := c.Get(pricesURL)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	var m map[string]json.RawMessage
	if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(b, &m) != nil || len(m) == 0 {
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
			if r, ok := m[k]; ok && (r.In > 0 || r.Out > 0) {
				return r, true
			}
		}
	}
	best, found := "", Rate{}
	for k, r := range m { // a name the table writes with its date, not another version's: the first such, the same each time
		if strings.HasPrefix(k, model) && dated.ReplaceAllString(k, "") == model && (r.In > 0 || r.Out > 0) && (best == "" || k < best) {
			best, found = k, r
		}
	}
	return found, best != ""
}

// usd: what one reply cost; a cache write kept an hour costs more where the table says how much, else twice input.
func usd(r Rate, u tokenUsage) float64 {
	w1h := u.Creation.H1
	w5 := u.Write - w1h
	r1h := r.Write1h
	if r1h == 0 {
		r1h = 2 * r.In
	}
	return float64(u.Input)*r.In + float64(w5)*r.Write + float64(w1h)*r1h + float64(u.Read)*r.Read + float64(u.Out)*r.Out
}
