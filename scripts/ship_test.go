//go:build darwin

// Package scripts tests ship.sh on a go, a launchctl and a daemon of its own: nothing of this machine's Crew is touched.
package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The stand-ins. The daemon is the file $HOME/.crew/daemon, which names the build that answers; a sleep is a second
// that takes no time: the kickstart's plan says at which of them the old daemon goes (DIES) and the new one is up (UP).
var stubs = map[string]string{
	"go": `[[ $1 == build ]] || exit 0
n=$(($(cat "$W/builds" 2>/dev/null || echo 0) + 1)); echo $n > "$W/builds"
cat > "$3" <<EOF
#!/bin/bash
# build $n
[[ \$1 == rooms ]] || exit 0
for ((i = 0; i < 20; i++)); do # as a command waits 20 s for a managed daemon
  [[ -e \$HOME/.crew/daemon ]] && { echo "build$n asked, \$(cat \$HOME/.crew/daemon) answered" >> \$W/log; exit 0; }
  sleep 1
done
exit 1
EOF
chmod +x "$3"
/bin/sleep ${SLOW:-0}`,
	"launchctl": `[[ -z ${NOKICK:-} ]] || { echo "Could not find service" >&2; exit 113; }
echo 0 > "$W/ticks"; echo "${DIES:-0} ${UP:-1} $(sed -n 's/^# build //p' "$HOME/.local/bin/crew")" > "$W/plan"
[[ ${DIES:-0} != 0 ]] || rm -f "$HOME/.crew/daemon" "$HOME/.crew/crew.sock"`,
	"curl": `[[ -e $HOME/.crew/daemon ]]`,
	"sleep": `[[ -e $W/plan ]] || exit 0
read -r dies up build < "$W/plan"
t=$(($(cat "$W/ticks") + 1)); echo $t > "$W/ticks"
[[ $t != "$dies" ]] || rm -f "$HOME/.crew/daemon" "$HOME/.crew/crew.sock"
[[ $t != "$up" ]] || { echo "build$build" > "$HOME/.crew/daemon"; rm -f "$HOME/.crew/crew.sock"; : > "$HOME/.crew/crew.sock"; }`,
}

type world struct {
	t    *testing.T
	home string
	env  []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := t.TempDir()
	for _, d := range []string{"bin", "home/.local/bin", "home/.crew", "tmp"} {
		if err := os.MkdirAll(filepath.Join(w, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(w, "bin", name), []byte("#!/bin/bash\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &world{t, filepath.Join(w, "home"), append(os.Environ(), "W="+w, "HOME="+filepath.Join(w, "home"), "TMPDIR="+filepath.Join(w, "tmp"),
		"PATH="+filepath.Join(w, "bin")+":"+os.Getenv("PATH"), "CREW_HOME=")}
}

// ship runs the script once: what it said, and whether it failed.
func (w *world) ship(env ...string) (string, bool) {
	cmd := exec.Command("bash", "ship.sh", "--no-tests")
	cmd.Env = append(w.env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err != nil
}

func (w *world) read(path string) string {
	b, _ := os.ReadFile(filepath.Join(w.home, path))
	return string(b)
}

// kickstart -k does not wait, and the daemon it stops answers until its loops' runs end: the script asked that one,
// said the build had landed, and the new daemon had never started.
func TestShipAsksTheNewDaemonNotTheOneItStops(t *testing.T) {
	w := newWorld(t)
	if out, failed := w.ship(); failed {
		t.Fatalf("the first build: %s", out)
	}
	os.WriteFile(filepath.Join(w.home, ".crew/crew.log"), []byte("2026/12/24 09:31:42 crew: serving\npanic: assignment to entry in nil map\n\ngoroutine 1 [running]:\nmain.main()\n\tmain.go:16 +0x74\n"), 0o600)
	out, failed := w.ship("DIES=2", "UP=never")
	if !failed || !strings.Contains(out, "the new daemon does not answer; the one before: mv ") {
		t.Fatalf("a build that never started, the old daemon answering 2 s more: failed %v\n%s", failed, out)
	}
	if !strings.Contains(out, "\npanic: assignment to entry in nil map\n") || strings.Contains(out, "main.go:16") {
		t.Fatalf("why it does not answer is in its log, and it says:\n%s", out)
	}
}

// launchd starts a replaced binary 10 s after its first spawn fails, past the old daemon's last seconds: a command's 20 s
// were over, and a build that landed was called one that does not answer.
func TestShipWaitsForADaemonThatIsLate(t *testing.T) {
	w := newWorld(t)
	w.ship()
	if out, failed := w.ship("DIES=5", "UP=22"); failed || !strings.Contains(w.read("../log"), "build2 asked, build2 answered") {
		t.Fatalf("the new daemon up 22 s after the kickstart: failed %v\n%s", failed, out)
	}
}

// A restart launchd refused leaves the new binary in place: the script says how to go back, as when the daemon is silent.
func TestShipSaysHowToGoBackWhenLaunchdRefuses(t *testing.T) {
	w := newWorld(t)
	w.ship()
	if out, failed := w.ship("NOKICK=1"); !failed || !strings.Contains(out, "the one before: mv ") {
		t.Fatalf("failed %v\n%s", failed, out)
	}
}

// crew.old is what the script says to go back to: after a build that did not start, the next ship put that build there,
// and the last one that worked was gone.
func TestShipKeepsTheLastBuildThatWorked(t *testing.T) {
	w := newWorld(t)
	w.ship()
	w.ship()
	if out, failed := w.ship("UP=never"); !failed {
		t.Fatalf("a build that never started: %s", out)
	}
	if out, failed := w.ship(); failed {
		t.Fatalf("the build after it: %s", out)
	}
	if bin, old := w.read(".local/bin/crew"), w.read(".local/bin/crew.old"); !strings.Contains(bin, "# build 4\n") || !strings.Contains(old, "# build 2\n") {
		t.Fatalf("crew is not build 4 or crew.old not build 2:\n%.30s\n%.30s", bin, old)
	}
}

// Two people's sessions ship at once: they built one crew.new, one of them landed the other's build as its own, and the
// other stopped at a file that was gone.
func TestShipOneAtATime(t *testing.T) {
	w := newWorld(t)
	w.ship()
	first := make(chan string, 1)
	go func() {
		out, failed := w.ship("SLOW=0.5")
		if failed {
			out = "failed: " + out
		}
		first <- out
	}()
	for w.read("../builds") != "2\n" {
		time.Sleep(10 * time.Millisecond)
	}
	out, failed := w.ship()
	if one := <-first; failed || strings.HasPrefix(one, "failed") {
		t.Fatalf("the first: %s\nthe second, failed %v: %s", one, failed, out)
	}
	if bin, old := w.read(".local/bin/crew"), w.read(".local/bin/crew.old"); !strings.Contains(bin, "# build 3\n") || !strings.Contains(old, "# build 2\n") {
		t.Fatalf("crew is not build 3 or crew.old not build 2:\n%.30s\n%.30s", bin, old)
	}
}

// A ship cut short as it keeps the build in place, by a full disk or a kill, leaves crew.old as it was: a half of a
// binary is no way back.
func TestShipCutShortLeavesTheWayBack(t *testing.T) {
	w := newWorld(t)
	w.ship()
	w.ship()
	was := w.read(".local/bin/crew.old")
	cp := filepath.Join(w.home, "../bin/cp")
	if err := os.WriteFile(cp, []byte("#!/bin/bash\nhead -c 9 \"${@: -2:1}\" > \"${@: -1}\"; kill -9 $PPID\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, failed := w.ship(); !failed || was == "" || w.read(".local/bin/crew.old") != was {
		t.Fatalf("failed %v, crew.old was %d bytes and is %d", failed, len(was), len(w.read(".local/bin/crew.old")))
	}
}
