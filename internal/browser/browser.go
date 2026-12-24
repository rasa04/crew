// Package browser is Crew's browser for agents: Playwright's chromium headless shell, a process of its own beside
// the person's Chrome (never a second Chrome in the Dock), one per profile — an agent's name by default — its login
// kept in the profile, closed after 3 h without use. Pages are driven by run.mjs on Playwright: by what is on the
// page, not by coordinates.
package browser

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rasa04/crew/internal/platform"
)

// PW: the playwright-core Crew puts into its own folder; its headless shell is the one Playwright downloads for it.
const PW = "1.64.1"

// Idle: a browser no up or run has touched for this long closes; CREW_BROWSER_IDLE sets another.
func idle() time.Duration {
	if d, err := time.ParseDuration(platform.Getenv("BROWSER_IDLE")); err == nil && d > 0 {
		return d
	}
	return 3 * time.Hour
}

//go:embed run.mjs
var runJS []byte

var nameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`) // not a flag: --profile $NAME --port 9334 with no NAME opened a profile «--port»

func root(home string) string             { return filepath.Join(home, "browser") }
func profileDir(home, name string) string { return filepath.Join(root(home), "profiles", name) }

// Cmd: crew browser …, its arguments raw: a run's steps carry words of their own (--pick, --dry).
func Cmd(home string, args []string) error {
	var name, port string
	var rest, extra []string
	for i := 0; i < len(args); i++ {
		flag, val, joined := strings.Cut(args[i], "=") // --arg=A as well as --arg A
		switch flag {
		case "--profile", "--as", "--port", "--arg":
			if !joined {
				if i++; i == len(args) {
					return fmt.Errorf("%s needs a value", flag)
				}
				val = args[i]
			}
			if flag == "--port" {
				port = val
			} else if flag == "--arg" {
				extra = append(extra, val)
			} else if name == "" || flag == "--profile" {
				name = val
			}
		default:
			rest = append(rest, args[i])
		}
	}
	name = cmp.Or(name, platform.Getenv("AS"), "human")
	if !nameRe.MatchString(name) {
		return fmt.Errorf("browser profile %q: letters, digits, - and _, no - first", name)
	}
	if len(rest) == 0 { // as crew alone does: agents run it bare to read it
		rest = []string{"help"}
	}
	switch rest[0] {
	case "help", "--help", "-h":
		fmt.Println(Usage)
		return nil
	case "up":
		if len(rest) > 1 { // dropped without a word, a flag of the browser's own opened another host than asked
			return fmt.Errorf("crew browser up has no %q (crew browser --help); the browser's own flags go as --arg='--flag=value'", rest[1])
		}
		if extra != nil {
			if err := setArgs(home, name, extra); err != nil {
				return err
			}
		}
		p, err := Up(home, name, port)
		if err == nil {
			fmt.Printf("browser on %d, profile %s\n", p, name)
		}
		return err
	case "down":
		return Down(home, name)
	case "ls":
		return ls(home)
	case "host": // started by up, detached: the browser's keeper
		if len(rest) < 2 {
			return errors.New("browser host PORT")
		}
		return host(home, name, rest[1])
	}
	if rest[0] != "run" && !bytes.Contains(runJS, []byte("case '"+rest[0]+"':")) { // a word that is no step starts no browser
		return fmt.Errorf("crew browser has no %q; crew browser --help lists what it has", rest[0])
	}
	return Run(home, name, rest)
}

const Usage = `crew browser — a headless browser of Playwright's for agents, one per profile (--profile, else your Crew name)
  crew browser up [--port N] [--arg A]…   start it (once), print its port; it closes after 3 h without use;
                                    --arg: the browser's own flags for this profile, kept for its later starts
                                    (--arg='--host-resolver-rules=MAP *.example.com 10.0.0.1')
  crew browser down | ls            close it | the profiles and the browsers up
  crew browser nav URL | click T | fill T TEXT | wait T [SEC] | gone T [SEC] | text [T] | url | eval JS | shot FILE | key K
  crew browser click X until Y [SEC]   click X until Y shows (!Y: is gone), 3 clicks at most
  crew browser xhr on [RE]|off|clear|log [RE] [--pick a.b]|body N|resend N [JS]   the page's XHR and fetch
  crew browser cookies JAR          a curl cookie jar into the browser
  crew browser run [--dry] 'nav URL; click text=Save until .done; shot a.png'   steps in one call, stops at the first that fails
T: a CSS selector or text=Words. Any Playwright script reaches the browser at http://127.0.0.1:PORT (connectOverCDP).`

// alive: the port of the profile's browser if it answers: that very browser, by the id it wrote after its port. A port
// left in the file by a machine switched off may be another profile's browser by now, with another agent's logins.
func alive(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, "DevToolsActivePort"))
	if err != nil {
		return 0
	}
	port, id, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	p, _ := strconv.Atoi(port)
	if p == 0 || id == "" {
		return 0
	}
	c := http.Client{Timeout: 2 * time.Second}
	r, err := c.Get("http://127.0.0.1:" + strconv.Itoa(p) + "/json/version")
	if err != nil {
		return 0
	}
	defer r.Body.Close()
	if v, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16)); !strings.Contains(string(v), id) {
		return 0
	}
	return p
}

func touch(dir string) {
	now := time.Now()
	if os.Chtimes(filepath.Join(dir, "used"), now, now) != nil {
		os.WriteFile(filepath.Join(dir, "used"), nil, 0o600)
	}
}

// Up: the profile's browser, started if it is not up; its port.
func Up(home, name, port string) (int, error) {
	dir := profileDir(home, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	touch(dir)
	if p := alive(dir); p != 0 {
		if port != "" && port != strconv.Itoa(p) {
			return 0, fmt.Errorf("profile %s is up on %d, not %s: crew browser down --profile %s first", name, p, port, name)
		}
		return p, nil
	}
	if port != "" { // chromium says nothing of a port that is taken: it listens on ::1, where no one asks it
		l, err := net.Listen("tcp4", "127.0.0.1:"+port)
		if err != nil {
			return 0, fmt.Errorf("--port %s: %w; give another, or none", port, err)
		}
		l.Close()
	}
	if _, err := Ensure(home); err != nil {
		return 0, err
	}
	lock, err := platform.LockWait(filepath.Join(dir, "up.lock")) // two ups at once start one browser
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if p := alive(dir); p != 0 {
		return p, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	os.Remove(filepath.Join(dir, "stop"))
	log, _ := os.OpenFile(filepath.Join(dir, "host.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if log != nil {
		defer log.Close()
	}
	if _, err := platform.StartDetached(exe, []string{"browser", "host", cmp.Or(port, "0"), "--profile", name}, dir, log); err != nil {
		return 0, err
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if p := alive(dir); p != 0 {
			return p, nil
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "host.log"))
	return 0, fmt.Errorf("the browser of profile %s did not answer in 20 s: crew browser down --profile %s, then again. %s", name, name, strings.TrimSpace(string(b)))
}

// host keeps the browser: one per profile (its lock), closed at a stop, after idle() unused, with its own end.
func host(home, name, port string) error {
	dir := profileDir(home, name)
	lock, err := platform.LockFile(filepath.Join(dir, "host.lock"))
	for end := time.Now().Add(10 * time.Second); errors.Is(err, platform.ErrLocked) && time.Now().Before(end); { // the last one still closing: it answers no more
		time.Sleep(100 * time.Millisecond)
		lock, err = platform.LockFile(filepath.Join(dir, "host.lock"))
	}
	if errors.Is(err, platform.ErrLocked) {
		return nil
	} else if err != nil {
		return err
	}
	defer lock.Close()
	go dropCaches(home, time.Now())
	shell, err := Ensure(home)
	if err != nil {
		return err
	}
	os.Remove(filepath.Join(dir, "DevToolsActivePort"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	argv := []string{"--remote-debugging-port=" + port, "--user-data-dir=" + dir, "--ignore-certificate-errors", "--window-size=1440,900", "--no-first-run"}
	if b, err := os.ReadFile(filepath.Join(dir, "args")); err == nil {
		argv = append(argv, strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })...)
	}
	// The pipe of its DevTools, held open and never used: the browser quits by itself, its profile written out, once
	// that closes: at a stop, and when the keeper is killed.
	quit := cancel
	var pipe []*os.File
	if runtime.GOOS != "windows" { // no extra files for a process there
		in, hold, err := os.Pipe()
		if err != nil {
			return err
		}
		out, answers, err := os.Pipe()
		if err != nil {
			return err
		}
		defer out.Close()
		argv, pipe = append(argv, "--remote-debugging-pipe"), []*os.File{in, answers}
		quit = func() { hold.Close() }
	}
	cmd := exec.CommandContext(ctx, shell, append(argv, "about:blank")...)
	platform.Child(cmd) // its renderers go with it
	cmd.ExtraFiles = pipe
	if err := cmd.Start(); err != nil {
		return err
	}
	for _, f := range pipe {
		f.Close()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
		}
		st, err := os.Stat(filepath.Join(dir, "used"))
		if _, stop := os.Stat(filepath.Join(dir, "stop")); stop == nil || err != nil || time.Since(st.ModTime()) > idle() {
			quit()
			defer time.AfterFunc(5*time.Second, cancel).Stop() // it hangs
			<-done
			os.Remove(filepath.Join(dir, "stop"))
			os.Remove(filepath.Join(dir, "DevToolsActivePort"))
			return nil
		}
	}
}

// dropCaches: a profile nobody opened for a week keeps its login, not the pages' caches: up to 400 MB each, and profiles only add up.
func dropCaches(home string, now time.Time) {
	used, _ := filepath.Glob(filepath.Join(root(home), "profiles", "*", "used"))
	for _, u := range used {
		dir := filepath.Dir(u)
		lock, err := platform.LockFile(filepath.Join(dir, "host.lock"))
		if err != nil {
			continue // up
		}
		if st, err := os.Stat(u); err == nil && now.Sub(st.ModTime()) > 7*24*time.Hour {
			for _, c := range []string{"Cache", "Code Cache"} {
				os.RemoveAll(filepath.Join(dir, "Default", c))
			}
		}
		lock.Close()
	}
}

// setArgs: the browser's own flags for the profile, one a line, read by each start; a browser up keeps the ones
// it started with, so new ones wait for a down.
func setArgs(home, name string, args []string) error {
	dir := profileDir(home, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	old, _ := os.ReadFile(filepath.Join(dir, "args"))
	now := strings.Join(slices.DeleteFunc(args, func(a string) bool { return a == "" }), "\n")
	if string(old) == now {
		return nil
	}
	if alive(dir) != 0 {
		return fmt.Errorf("profile %s is up with other flags: crew browser down --profile %s first", name, name)
	}
	return platform.WriteFile(filepath.Join(dir, "args"), []byte(now))
}

// Down closes the profile's browser.
func Down(home, name string) error {
	dir := profileDir(home, name)
	closed := func() bool { // one that hung answers no more, and its keeper holds the profile all the same
		lock, err := platform.LockFile(filepath.Join(dir, "host.lock"))
		if err == nil {
			lock.Close()
		}
		return alive(dir) == 0 && !errors.Is(err, platform.ErrLocked)
	}
	if closed() {
		fmt.Printf("profile %s: no browser up\n", name)
		return nil
	}
	if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
		return err
	}
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if closed() {
			fmt.Printf("profile %s: browser closed\n", name)
			return nil
		}
	}
	return fmt.Errorf("profile %s: the browser is still up after 10 s", name)
}

func ls(home string) error {
	es, _ := os.ReadDir(filepath.Join(root(home), "profiles"))
	for _, e := range es {
		if !e.IsDir() {
			continue
		}
		if p := alive(profileDir(home, e.Name())); p != 0 {
			fmt.Printf("%s\tup on %d\n", e.Name(), p)
		} else {
			fmt.Printf("%s\tdown\n", e.Name())
		}
	}
	return nil
}

// opensRe: a command that needs no page open before it.
var opensRe = regexp.MustCompile(`^(run --dry |(run\s+)?(nav|cookies|xhr on|xhr off)\b)`)

// Run: a page command or a run of steps in the profile's browser, started if it is not up.
func Run(home, name string, args []string) error {
	which := func() []byte {
		b, _ := os.ReadFile(filepath.Join(profileDir(home, name), "DevToolsActivePort"))
		return b
	}
	was := which()
	port, err := Up(home, name, "")
	if err != nil {
		return err
	}
	if !bytes.Equal(was, which()) && !opensRe.MatchString(strings.Join(args, " ")) { // it fell, or 3 h passed: the page the agent goes on from is gone
		fmt.Fprintf(os.Stderr, "crew browser: the browser of profile %s was not up: a new one is on a blank page, the logins kept: open your page first (nav)\n", name)
	}
	js := filepath.Join(root(home), "run.mjs")
	if b, _ := os.ReadFile(js); !slices.Equal(b, runJS) {
		if err := platform.WriteFile(js, runJS); err != nil {
			return err
		}
	}
	cmd := exec.Command("node", append([]string{js}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "CDP_PORT="+strconv.Itoa(port), "PW_DIR="+filepath.Join(root(home), "pw"),
		"BROWSER_DIR="+profileDir(home, name),
		"no_proxy=127.0.0.1", "NO_PROXY=127.0.0.1") // the browser is all run.mjs talks to, and Playwright asks a machine's proxy for it
	err = cmd.Run()
	touch(profileDir(home, name))
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		os.Exit(ee.ExitCode()) // run.mjs said why
	}
	return err
}

// downloadTime: how long the shell's 100 MB may take. A stalled download Playwright ends itself; one cut starts anew.
var downloadTime = 30 * time.Minute

// Ensure: Playwright in Crew's folder and its headless shell, put there once; the shell's path.
func Ensure(home string) (string, error) {
	if _, err := exec.LookPath("node"); err != nil {
		return "", errors.New("crew browser needs Node.js (18 or later) on PATH")
	}
	dir := filepath.Join(root(home), "pw")
	pkg := filepath.Join(dir, "node_modules", "playwright-core")
	have := func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "node_modules", ".package-lock.json")) // npm's last word: a package.json comes before the rest
		return strings.Contains(string(b), `"version": "`+PW+`"`)
	}
	if have() && shellPath() != "" {
		return shellPath(), nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	fmt.Fprintln(os.Stderr, "crew browser: downloading Playwright and its browser, once, for a few minutes")
	lock, err := platform.LockWait(filepath.Join(root(home), "pw.lock")) // agents that come at once install it once
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if !have() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "npm", "install", "--prefix", dir, "--no-audit", "--no-fund", "--silent", "playwright-core@"+PW).CombinedOutput(); err != nil {
			return "", fmt.Errorf("npm install playwright-core@%s: %v %s", PW, err, strings.TrimSpace(string(out)))
		}
	}
	if s := shellPath(); s != "" {
		return s, nil
	}
	ctx, cancel := context.WithTimeoutCause(context.Background(), downloadTime, fmt.Errorf("not here in %s: is the network up?", downloadTime))
	defer cancel()
	if out, err := exec.CommandContext(ctx, "node", filepath.Join(pkg, "cli.js"), "install", "chromium-headless-shell").CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx) // not «signal: killed»
		}
		return "", fmt.Errorf("playwright install chromium-headless-shell: %v %s", err, strings.TrimSpace(string(out)))
	}
	if s := shellPath(); s != "" {
		return s, nil
	}
	return "", errors.New("Playwright's headless shell is not where Playwright keeps its browsers")
}

// shellPath: the newest headless shell in Playwright's browsers folder.
func shellPath() string {
	base := os.Getenv("PLAYWRIGHT_BROWSERS_PATH")
	if base == "" {
		h, _ := os.UserHomeDir()
		switch runtime.GOOS {
		case "darwin":
			base = filepath.Join(h, "Library", "Caches", "ms-playwright")
		case "windows":
			base = filepath.Join(os.Getenv("LOCALAPPDATA"), "ms-playwright")
		default:
			base = filepath.Join(h, ".cache", "ms-playwright")
		}
	}
	exe := "chrome-headless-shell"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	m, _ := filepath.Glob(filepath.Join(base, "chromium_headless_shell-*", "chrome-headless-shell-*", exe))
	m = slices.DeleteFunc(m, func(p string) bool { // half unpacked: a full disk or a killed install, or another agent's still at it
		_, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(p)), "INSTALLATION_COMPLETE"))
		return err != nil
	})
	slices.SortFunc(m, func(a, b string) int { return revision(b) - revision(a) })
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

func revision(p string) int {
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if r, ok := strings.CutPrefix(part, "chromium_headless_shell-"); ok {
			n, _ := strconv.Atoi(r)
			return n
		}
	}
	return 0
}
