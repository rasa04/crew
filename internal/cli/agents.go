package cli

// Commands on agents: who joins and leaves Crew, how they are named and shown,
// what they start on, and what a session's mod reports of them.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/agent"
	"github.com/rasa04/crew/internal/blob"
	"github.com/rasa04/crew/internal/client"
	"github.com/rasa04/crew/internal/flow"
	"github.com/rasa04/crew/internal/fold"
	"github.com/rasa04/crew/internal/mcp"
	"github.com/rasa04/crew/internal/platform"
	"github.com/rasa04/crew/internal/store"
)

// askingCmd is a session's PermissionRequest hook: crew asking < the hook's
// input. The page says which agent waits on the prompt; the hook says nothing
// and decides nothing, so the prompt shows as ever.
func askingCmd(dir string) error {
	var in json.RawMessage
	if json.NewDecoder(io.LimitReader(os.Stdin, 1<<20)).Decode(&in) != nil {
		return nil
	}
	if c := client.Socket(dir); c.Alive() { // a daemon down is not started or waited for: the prompt would wait with it
		c.Post("/api/asking", in, nil)
	}
	return nil
}

func joinCmd(c *client.Client, pos []string) error {
	var out struct{ Pub, Gender, Display string }
	if err := c.Post("/api/join", map[string]string{"name": pos[0]}, &out); err != nil {
		return err
	}
	fmt.Println(pos[0], out.Pub)
	if t := mcp.Speaks(pos[0], out.Gender, out.Display); t != "" {
		fmt.Println(t[1:])
	}
	return nil
}

func leaveCmd(c *client.Client, pos []string) error {
	names := list(pos[0])
	if len(names) == 0 { // a variable that is not set: nobody left, and it is not said done
		return errors.New("name the agents to leave: crew leave eva,kay")
	}
	return c.Post("/api/unlisten", map[string][]string{"names": names}, nil)
}

// removeCmd: the human removes agents from Crew, as the page does.
func removeCmd(c *client.Client, pos []string) error {
	if inAgent() {
		return errors.New("removing an agent is the human's or the orchestrator's (its tool remove): run crew remove in a terminal of your own")
	}
	names := list(pos[0])
	if len(names) == 0 {
		return errors.New("name the agents to remove: crew remove eva,kay")
	}
	for _, n := range names {
		if err := c.Post("/api/drop", map[string]string{"name": n}, nil); err != nil {
			return err
		}
		fmt.Println(n, "removed")
	}
	return nil
}

// nameCmd prints a new agent's handle and name: join it under the handle.
func nameCmd(c *client.Client, pos []string) error {
	var out struct{ Name, Display string }
	if err := c.Post("/api/name", map[string]string{"role": strings.Join(pos, "")}, &out); err != nil {
		return err
	}
	fmt.Printf("%s\t%s\n", out.Name, out.Display)
	return nil
}

func personCmd(c *client.Client, pos []string) error {
	if len(pos) == 0 { // the human: who agents speak to, and how (the mod tells its agents)
		var who struct{ Name string }
		var m map[string]fold.Person
		if err := c.Get("/api/whoami", &who); err != nil {
			return err
		}
		if err := c.Get("/api/people", &m); err != nil {
			return err
		}
		p := m[who.Name]
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"name": who.Name, "display": p.Display, "gender": p.Gender})
	}
	if k, _, field := strings.Cut(pos[0], "="); field { // read as a name, it printed an empty record: set, one thought
		return fmt.Errorf("whose %s? crew person NAME %s", k, strings.Join(pos, " "))
	}
	if len(pos) == 1 {
		var m map[string]fold.Person
		if err := c.Get("/api/people", &m); err != nil {
			return err
		}
		p := m[pos[0]]
		p.At = 0 // when it changed is the devices' to trade by
		return json.NewEncoder(os.Stdout).Encode(p)
	}
	q, err := kv(pos[1:], "avatar", "display", "gender", "role")
	if err != nil {
		return err
	}
	if v := q["avatar"]; v != "" {
		refs, err := blob.Attach(platform.Home(), []string{v})
		if err != nil {
			return err
		}
		q["avatar"] = blob.File(refs[0].Sha, refs[0].Name)
	}
	q["name"] = pos[0]
	if !inAgent() { // the human's own terminal: an agent's role is theirs to set, as on the page
		q["human"] = "1"
	}
	var m map[string]fold.Person
	return c.Post("/api/people", q, &m)
}

// settingCmd: what a plugin's setting holds. With no key, the plugins'
// settings; a key, the agents with a record and their fields; a name, its
// fields, a secret only whether it is set, or with --env all of them as shell
// exports; fields after the name set them.
func settingCmd(c *client.Client, pos []string, fl map[string]string) error {
	f := flow.Installed()
	if len(pos) == 0 {
		for _, p := range f.Plugins {
			for _, s := range p.Settings {
				fmt.Printf("%s\t%s\t%s\n", p.Name, s.Key, s.Role)
			}
		}
		return nil
	}
	s, ok := f.Setting(pos[0])
	if !ok {
		return errors.New("no plugin has the setting " + pos[0])
	}
	if len(pos) > 2 {
		if inAgent() { // an agent reads its own record; what the records hold is the human's
			return errors.New("plugin settings are the human's: set them on the page or in a terminal of your own")
		}
		var keys []string
		for _, x := range s.Fields {
			keys = append(keys, x.Key)
		}
		q, err := kv(pos[2:], keys...)
		if err != nil {
			return err
		}
		var m map[string]any
		return c.Post("/api/settings", map[string]any{"key": s.Key, "name": pos[1], "fields": q}, &m)
	}
	var all map[string]agent.Records
	if err := c.Get("/api/settings", &all); err != nil {
		return err
	}
	m := all[s.Key]
	plain := func(r map[string]string) string {
		var out []string
		for _, x := range s.Fields {
			v := r[x.Key]
			if x.Secret {
				v = map[bool]string{true: "set", false: "none"}[v != ""]
			}
			out = append(out, x.Key+"="+v)
		}
		return strings.Join(out, " ")
	}
	if len(pos) == 1 {
		for _, n := range slices.Sorted(maps.Keys(m)) {
			fmt.Printf("%s\t%s\n", n, plain(m[n]))
		}
		return nil
	}
	if fl["env"] == "" {
		fmt.Println(plain(m[pos[1]]))
		return nil
	}
	env, err := agent.Env(s, pos[1], m[pos[1]])
	if err != nil {
		return err
	}
	fmt.Println(env)
	return nil
}

func agentsCmd(c *client.Client, as string, pos []string) error {
	var p agent.Prefs
	if len(pos) == 1 && !strings.Contains(pos[0], "=") { // a role's start, for an orchestrator to pass in its spawn call
		if err := c.Get("/api/agents", &p); err != nil {
			return err
		}
		r := pos[0]
		if r == store.Orchestrator { // a session on its own harness's start, not the agents'
			return nil
		}
		var h agent.Harness
		if err := c.Get("/api/harness", &h); err != nil {
			return err
		}
		model, effort := cmp.Or(p.Models[r], p.Model), cmp.Or(p.Efforts[r], p.Effort)
		if !slices.Contains(h.ModelNames(), model) { // a default another harness has no such name for
			model = ""
		}
		if !slices.Contains(h.EffortNames(), effort) {
			effort = ""
		}
		var out []string // what is set: the rest is the harness's own
		for k, v := range map[string]string{"model": model, "effort": effort, "context": strconv.Itoa(p.Context[r])} {
			if v != "" && v != "0" {
				out = append(out, k+"="+v)
			}
		}
		slices.Sort(out)
		fmt.Println(strings.Join(out, " "))
		return nil
	}
	if len(pos) > 0 {
		if inAgent() && !(as == store.Orchestrator && !slices.ContainsFunc(pos, func(a string) bool { // one agent's model, the orchestrator sets for its human
			return !strings.HasPrefix(a, "named=") && !strings.HasPrefix(a, "named-effort=")
		})) {
			return errors.New("what agents start on is the human's: set it on the page or in a terminal of your own; the orchestrator sets one agent's, named= and named-effort=, for its human")
		}
		f, err := kv(pos, "model", "effort", "explore", "context", "off", "named", "named-effort")
		if err != nil {
			return err
		}
		for k, v := range f { // the word the help and the refusals say
			f[k] = strings.TrimSuffix(v, ":none")
		}
		if o, ok := f["off"]; ok { // off=tester:WebFetch,WebSearch
			role, ts, _ := strings.Cut(o, ":")
			p.Off = map[string][]string{role: append([]string{}, list(ts)...)}
		}
		if nm, ok := f["named"]; ok { // named=auditor:fable, named=auditor: its role's again
			name, model, _ := strings.Cut(nm, ":")
			p.Named = map[string]string{name: model}
		}
		if ne, ok := f["named-effort"]; ok { // named-effort=auditor:max
			name, effort, _ := strings.Cut(ne, ":")
			p.NamedEfforts = map[string]string{name: effort}
		}
		p.Model, p.Effort, p.Explore = f["model"], f["effort"], f["explore"]
		if c := f["context"]; c != "" { // context=default:200000
			role, n, _ := strings.Cut(c, ":")
			w, err := strconv.Atoi(n)
			if err != nil {
				return fmt.Errorf("context=%s: a role and its tokens, default:200000", c)
			}
			p.Context = map[string]int{role: w}
		}
		if err := c.Post("/api/agents", p, &p); err != nil {
			return err
		}
	} else if err := c.Get("/api/agents", &p); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(p)
}

func busyCmd(c *client.Client, pos []string, fl map[string]string) error {
	d := 3 * time.Minute
	if fl["off"] != "" {
		d = 0
	} else if fl["for"] != "" {
		var err error
		if d, err = duration("for", fl["for"]); err != nil {
			return err
		}
	}
	tokens, _ := strconv.ParseInt(fl["tokens"], 10, 64)
	window, _ := strconv.ParseInt(fl["window"], 10, 64)
	return c.Post("/api/busy", map[string]any{"name": pos[0], "for": int64(d / time.Second),
		"tokens": tokens, "transcript": fl["transcript"], "window": window}, nil)
}
