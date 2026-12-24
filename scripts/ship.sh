#!/usr/bin/env bash
# Ship a build to the live daemon: tests, build, install, restart, commit.
# The last build whose daemon answered stays beside it, as crew.old.
#
#   scripts/ship.sh [--dry-run] [--no-tests] [-m "message" path...]
#
# Stops at the first failure. Test output goes to a log under a temp dir;
# the tail and the exit status are printed.
#   --dry-run   tests still run; build, install, restart and commit are printed, not run
#   --no-tests  skip the tests
#   -m msg      commit the given paths after the restart (never git add -A);
#               without paths, prints what is uncommitted
# Push stays manual.
set -euo pipefail

cd "$(dirname "$0")/.."

dry=0 tests=1 msg=""
while (($#)); do
  case $1 in
    --dry-run) dry=1 ;;
    --no-tests) tests=0 ;;
    -m) msg=${2:?-m needs a message}; shift ;;
    --) shift; break ;;
    -*) echo "unknown flag: $1" >&2; exit 2 ;;
    *) break ;;
  esac
  shift
done
paths=("$@")
if ((${#paths[@]})) && [[ -z $msg ]]; then
  echo "paths given without -m" >&2; exit 2
fi
# A path that is not there stops it now, not after the restart.
((${#paths[@]} == 0)) || git add --dry-run -- "${paths[@]}" >/dev/null

bin=$HOME/.local/bin/crew
agent=gui/$(id -u)/lab.crew.daemon
sock=${CREW_HOME:-$HOME/.crew}/crew.sock
logs=$(mktemp -d)

step() {
  echo "+ $*"
  ((dry)) || "$@"
}

check() { # name dir cmd...
  local name=$1 dir=$2 log=$logs/$1.log rc=0
  shift 2
  echo "+ (cd $dir && $*) > $log"
  (cd "$dir" && "$@") >"$log" 2>&1 || rc=$?
  tail -n 15 "$log"
  echo "$name: exit $rc"
  ((rc == 0)) || exit "$rc"
}

if ((tests)); then
  check go . go test -race ./...
  check plugin claude-mod claude plugin test .
  check beholder mods/beholder node --test index.test.mjs
fi

bound() { stat -f %i "$sock" 2>/dev/null || true; } # the socket is made anew by each daemon that starts
failed() {
  echo "$1; the one before: mv $bin.old $bin && launchctl kickstart -k $agent" >&2
  exit 1
}

# One ship at a time: two at once build one crew.new, so the first lands the second's build as its own, and the second
# keeps that one, not tried yet, as crew.old. The lock goes with the script, however it ends.
if ((!dry)); then
  exec 9<"${bin%/*}"
  lockf -s -t 0 9 || { echo "another ship is under way; waiting for it"; lockf 9; }
fi
step go build -o "$bin.new" ./cmd/crew
# crew.old is the last build whose daemon answered: after a ship that failed, the binary in place is not it.
if [[ -e $bin ]] && { [[ ! -e $bin.old ]] || curl -sf -m 2 --unix-socket "$sock" http://crew/api/whoami >/dev/null; }; then
  step cp -c "$bin" "$bin.old.new" # cut short, it leaves crew.old whole; a clone, it needs no room on a full disk
  step mv "$bin.old.new" "$bin.old"
fi
step mv "$bin.new" "$bin"
was=$(bound)
step launchctl kickstart -k "$agent" || failed "launchd did not restart the daemon"
# kickstart does not wait: the daemon it stops answers for seconds more, and launchd starts the next one 10 s after
# a spawn that failed, as the first spawn of a replaced binary does. Only a socket made since is the new daemon's.
echo "+ $bin rooms"
if ((!dry)); then
  for ((i = 0; i < 30; i++)); do
    now=$(bound)
    [[ -z $now || $now == "$was" ]] || break
    sleep 1
  done
  if ((i == 30)) || ! "$bin" rooms >/dev/null 9<&-; then
    grep -E '^(panic|fatal error|SIG[A-Z]+|crew|[0-9/]{10} [0-9:]{8})' "${sock%/*}/crew.log" | tail -n 1 >&2 || true # why: not the end of a trace
    failed "the new daemon does not answer"
  fi
fi

if ((${#paths[@]})); then
  step git add -- "${paths[@]}"
  step git commit -m "$msg" -- "${paths[@]}"
else
  echo "uncommitted:"
  git status --short
fi
