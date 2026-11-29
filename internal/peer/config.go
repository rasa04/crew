package peer

// peers.json: whom this device dials, whom it lets in, and what that makes it trust.

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// Dial: a peer this device dials, in peers.json.
type Dial struct {
	Addr string `json:"addr"`
	Pub  string `json:"pub"`
	Name string `json:"name,omitempty"` // what the human calls the device: the page names it when it is down
	Room string `json:"room,omitempty"` // another person's room joined by invite: only it syncs, and they are no device of ours
}

// Guest: another person let into one room by invite, with one agent.
type Guest struct {
	Pub       string `json:"pub"`
	Name      string `json:"name"`
	Agent     string `json:"agent"`
	AgentName string `json:"agent_name"`
	Room      string `json:"room"`
}

// Config is peers.json: where this device listens for its other devices
// and their keys, the peers it dials, and its guests.
type Config struct {
	Listen string   `json:"listen,omitempty"`
	Allow  []string `json:"allow,omitempty"`
	Dial   []Dial   `json:"dial,omitempty"`
	Guests []Guest  `json:"guests,omitempty"` // served on the share listener, not this one
}

func peersPath(dir string) string { return filepath.Join(dir, "peers.json") }

// LoadConfig reads peers.json; none is an empty config.
func LoadConfig(dir string) (Config, error) {
	var c Config
	if err := platform.LoadJSON(peersPath(dir), &c); !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	return c, nil
}

// SaveConfig writes peers.json; the daemon reads it as it starts.
func SaveConfig(dir string, c Config) error { return platform.SaveJSON(peersPath(dir), c) }

// Trust: what the config says of other keys, for the store: the person's
// other devices, and whose rooms this device joined by invite.
func (c Config) Trust() store.Trust {
	t := store.Trust{Devices: slices.Clone(c.Allow), Hosts: map[string]string{}}
	for _, p := range c.Dial {
		if p.Room != "" { // another person's, for one room
			t.Hosts[p.Room] = p.Pub
			continue
		}
		t.Devices = append(t.Devices, p.Pub)
	}
	return t
}
