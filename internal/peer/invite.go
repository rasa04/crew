package peer

// Codes that let someone in: another person's agent into one room, another
// device of this person's into all of them.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/journal"
)

// Invite is what an invite code carries: where this machine answers, the
// room, and the token that is the password to come in by. A device's code
// carries the inviting device's key instead of a room.
type Invite struct {
	Addrs []string `json:"a"`
	Room  string   `json:"r,omitempty"`
	Pub   string   `json:"k,omitempty"`
	Token string   `json:"t"`
}

const (
	invitePrefix = "CREW1."
	devicePrefix = "CREWDEV1."
)

var tokenRe = regexp.MustCompile(`^[A-Z2-7]{16,64}$`)

// InviteCode: an invite's code, from the share listener's addresses
// (shareHosts).
func InviteCode(hosts []string, room, token string) string {
	c := Invite{Room: room, Token: token}
	for _, h := range hosts {
		c.Addrs = append(c.Addrs, strings.TrimPrefix(h, "http://"))
	}
	return encode(invitePrefix, c)
}

func encode(prefix string, c Invite) string {
	b, _ := json.Marshal(c)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseInvite reads an invite's code.
func ParseInvite(code string) (Invite, error) {
	c, ok := decode(invitePrefix, code)
	if !ok {
		return c, errors.New("that is not a Crew invite code")
	}
	return c, nil
}

func decode(prefix, code string) (Invite, bool) {
	var c Invite
	rest, ok := strings.CutPrefix(strings.TrimSpace(code), prefix)
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if !ok || err != nil || json.Unmarshal(b, &c) != nil || len(c.Addrs) == 0 || !tokenRe.MatchString(c.Token) {
		return c, false
	}
	for _, a := range c.Addrs {
		_, _, bad := net.SplitHostPort(a)
		if u, err := url.Parse("http://" + a); bad != nil || err != nil || u.Host != a { // no path in it: the code is another person's word on what this daemon asks
			return c, false
		}
	}
	return c, true
}

// JoinByInvite takes this device's agent into another person's room by the
// code they sent: their Crew admits it at the first of its addresses that
// answers, and this one dials theirs there for that room.
func (n *Node) JoinByInvite(code, agent string) (string, error) {
	s := n.s
	c, err := ParseInvite(code)
	if err != nil {
		return "", err
	}
	if err := s.Hostable(c.Room, ""); err != nil { // before the invite is spent
		return "", err
	}
	agentPub, err := s.Join(agent)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(Guest{Pub: s.OwnerKey(), Name: s.Owner(), Agent: agentPub, AgentName: agent})
	hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: stay, Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext}}
	var pd Dial
	said := fmt.Errorf("the inviter's Crew does not answer at %s", strings.Join(c.Addrs, ", "))
	// A network that keeps its clients apart, or one not shared, does not
	// answer, and on another network a stranger may: then the next one.
	for _, a := range c.Addrs {
		resp, err := hc.Post("http://"+a+"/i/"+c.Token+"/join", "application/json", bytes.NewReader(body))
		if err != nil {
			continue
		}
		var out struct{ Pub, Name, Room, Error string }
		json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && journal.IsHexID(out.Pub, 64) && fold.CheckName(out.Room) == nil && out.Room == c.Room {
			pd = Dial{Addr: a, Pub: out.Pub, Name: plain(out.Name), Room: out.Room}
			break
		}
		if out.Error != "" || out.Pub != "" {
			said = errors.New(cmp.Or(plain(out.Error), "the inviter's Crew answered with another room"))
		}
	}
	if pd.Addr == "" {
		return "", said
	}
	if err := s.Hostable(pd.Room, pd.Pub); err != nil {
		return "", err
	}
	n.mu.Lock()
	cfg, err := LoadConfig(n.dir)
	if err == nil {
		cfg.Dial = append(slices.DeleteFunc(cfg.Dial, func(x Dial) bool { return x.Pub == pd.Pub && x.Room == pd.Room }), pd)
		err = SaveConfig(n.dir, cfg)
	}
	if err == nil { // invited again: the dial by the older code may hold a gone address, or wait out a refusal
		n.peers = slices.DeleteFunc(n.peers, func(p *State) bool {
			old := p.Pub == pd.Pub && p.Room == pd.Room
			if old {
				p.stop()
			}
			return old
		})
	}
	n.mu.Unlock()
	if err != nil {
		return "", err
	}
	if err := s.Host(pd.Room, pd.Pub, agent); err != nil { // before anything of theirs comes: their word on their side counts
		return "", err
	}
	n.dial(pd)
	return pd.Room, nil
}

// deviceTTL: how long a device's invite code works.
const deviceTTL = 15 * time.Minute

// InviteDevice gives a code another device of this person's joins by, once
// within deviceTTL: where this one listens on the tailnet, its key and a token.
func (n *Node) InviteDevice() (string, error) {
	ips := tailnetIPs()
	if n.srv == nil {
		ip := "<this device's tailnet IP>"
		if len(ips) > 0 {
			ip = ips[0].String()
		}
		return "", fmt.Errorf("this device does not listen for its devices: run crew peer listen %s first", net.JoinHostPort(ip, "7879"))
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	host, port, err := net.SplitHostPort(n.Addr)
	if err != nil {
		return "", errors.New("the peer listener is not up yet: crew.log says why")
	}
	var addrs []string
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsUnspecified() { // it listens on all: its tailnet addresses
		for _, ip := range ips {
			addrs = append(addrs, net.JoinHostPort(ip.String(), port))
		}
	} else if OnTailnet(n.Addr) {
		addrs = []string{n.Addr}
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("%s is no tailnet address: devices sync over Tailscale only", n.Addr)
	}
	maps.DeleteFunc(n.invites, func(_ string, until time.Time) bool { return n.now().After(until) })
	token := rand.Text()
	n.invites[token] = n.now().Add(deviceTTL)
	return encode(devicePrefix, Invite{Addrs: addrs, Pub: n.s.OwnerKey(), Token: token}), nil
}

// invited: whether a device's invite token works; take spends it.
func (n *Node) invited(token string, take bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	until, ok := n.invites[token]
	ok = ok && !n.now().After(until)
	if take || !ok {
		delete(n.invites, token)
	}
	return ok
}

// join takes another device of this person's in by its invite's token: the
// token is the password, the request's signature proves the device's key.
// It answers with this device's name and the keys of its person's others.
// ponytail: those others do not learn the new device: it joins each of them
// too, until device keys are certified by their person's (BACKLOG, several
// people in one Crew).
func (n *Node) join(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	gone := func(w http.ResponseWriter) {
		http.Error(w, "the code was used or ran out: run crew peer invite there again", http.StatusNotFound)
	}
	if !n.invited(token, false) { // a stranger's body is never read
		gone(w)
		return
	}
	peerAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pub := r.Context().Value(peerKey{}).(string)
		if !n.invited(token, true) {
			gone(w)
			return
		}
		cfg, err := n.edit(func(c *Config) {
			if !slices.Contains(c.Allow, pub) {
				c.Allow = append(c.Allow, pub)
			}
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n.s.AddDevice(pub)
		name, _ := os.Hostname()
		name, _, _ = strings.Cut(name, ".")
		b, _ := json.Marshal(map[string]any{"name": name, "devices": slices.DeleteFunc(cfg.Trust().Devices, func(k string) bool { return k == pub })})
		n.answer(w, r, b)
	}), func(string) (*scope, bool) { return nil, true }).ServeHTTP(w, r)
}

// JoinDevice takes this device in as another of its person's by the code a
// device of theirs gave: that device answers at one of the code's addresses,
// signed by the code's key, and peers.json gets a dial to it and its
// person's other devices as this one's; a restart applies it.
func (n *Node) JoinDevice(code string) (Dial, error) {
	c, ok := decode(devicePrefix, code)
	if !ok || !journal.IsHexID(c.Pub, 64) {
		return Dial{}, errors.New("that is not a device's code: crew peer invite on the device gives one")
	}
	own := n.s.OwnerKey()
	if c.Pub == own {
		return Dial{}, errors.New("that is this device's own code")
	}
	hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: stay, Transport: &http.Transport{
		DialContext: (&net.Dialer{Timeout: 3 * time.Second, Control: dialTailnet}).DialContext,
	}}
	var err error
	for _, a := range c.Addrs {
		p := &peerClient{s: n.s, conf: Dial{Addr: a, Pub: c.Pub}, hc: hc}
		var resp *http.Response
		if resp, err = p.do(context.Background(), http.MethodPost, "/peer/join/"+c.Token, nil); err != nil {
			continue // another address of the device may answer
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if err := p.signed(resp, body); err != nil {
			return Dial{}, err
		}
		var out struct {
			Name    string
			Devices []string
		}
		json.Unmarshal(body, &out)
		pd := Dial{Addr: a, Pub: c.Pub, Name: out.Name}
		_, err := n.edit(func(cfg *Config) {
			cfg.Dial = append(slices.DeleteFunc(cfg.Dial, func(d Dial) bool {
				old := d.Room == "" && d.Addr == pd.Addr && d.Pub != pd.Pub // the device lost its key and made another: nobody answers by the old one, whose words stay the person's
				if old && !slices.Contains(cfg.Allow, d.Pub) {
					cfg.Allow = append(cfg.Allow, d.Pub)
				}
				return old || d.Pub == pd.Pub
			}), pd)
			for _, k := range out.Devices {
				if journal.IsHexID(k, 64) && k != own && !slices.Contains(cfg.Allow, k) {
					cfg.Allow = append(cfg.Allow, k)
				}
			}
		})
		return pd, err
	}
	return Dial{}, err
}
