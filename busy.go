package main

// Whether an agent works right now, and how full its context is: its
// session's mod says so while the agent calls tools and again when its turn
// ends (veche busy). It lives in the daemon's memory for the page alone,
// kept over a restart in busy.json: nothing is signed or synced, so another
// device's agents show only on their own device.
// ponytail: saved only when the daemon stops; a kill -9 loses it until the
// agents report again.

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"sync"
	"time"
)

type busyMap struct {
	mu    sync.Mutex
	until map[string]int64      // name → ms
	ctx   map[string]contextUse // name → its context at its last report
}

type contextUse struct {
	Tokens int64 `json:"tokens"`
	Window int64 `json:"window"`
}

// setContext keeps an agent's context fill until it reports again.
func (b *busyMap) setContext(name string, c contextUse) {
	if c.Tokens <= 0 || c.Window <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx == nil {
		b.ctx = map[string]contextUse{}
	}
	b.ctx[name] = c
}

func (b *busyMap) contexts() map[string]contextUse {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]contextUse, len(b.ctx))
	for n, c := range b.ctx {
		out[n] = c
	}
	return out
}

// lastContext reads a Claude Code transcript from its end: the input tokens
// of the last model response, cached or not, are the context it answered
// over. Only the tail is read, so a long transcript costs the same.
func lastContext(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	const tail = 512 << 10
	if st, err := f.Stat(); err == nil && st.Size() > tail {
		f.Seek(st.Size()-tail, io.SeekStart)
	}
	data, _ := io.ReadAll(f)
	lines := bytes.Split(data, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"usage"`)) {
			continue
		}
		var r struct {
			Message struct {
				Usage *struct {
					Input int64 `json:"input_tokens"`
					Write int64 `json:"cache_creation_input_tokens"`
					Read  int64 `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(lines[i], &r) == nil && r.Message.Usage != nil {
			u := r.Message.Usage
			return u.Input + u.Write + u.Read
		}
	}
	return 0
}

type busySaved struct {
	Until map[string]int64      `json:"until"`
	Ctx   map[string]contextUse `json:"ctx"`
}

func (b *busyMap) save(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, err := json.Marshal(busySaved{b.until, b.ctx})
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// load takes back what save kept; what ran out meanwhile list drops.
func (b *busyMap) load(path string) {
	var v busySaved
	if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &v) != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.until, b.ctx = v.Until, v.Ctx
}

// set marks name busy for d, or no longer busy when d is zero.
func (b *busyMap) set(name string, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = map[string]int64{}
	}
	if d <= 0 {
		delete(b.until, name)
		return
	}
	b.until[name] = time.Now().Add(d).UnixMilli()
}

// list: the names busy now, with until when.
func (b *busyMap) list() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UnixMilli()
	out := map[string]int64{}
	for n, t := range b.until {
		if t > now {
			out[n] = t
		} else {
			delete(b.until, n)
		}
	}
	return out
}
