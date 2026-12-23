#!/usr/bin/env bash
# Ship a build to the live daemon: tests, build, install, restart, commit.
# The binary it replaced stays beside it, as crew.old.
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

step go build -o "$bin.new" ./cmd/crew
[[ ! -e $bin ]] || step cp "$bin" "$bin.old"
step mv "$bin.new" "$bin"
step launchctl kickstart -k "$agent"
echo "+ $bin rooms" # waits for the daemon to answer
((dry)) || "$bin" rooms >/dev/null || {
  echo "the new daemon does not answer; the one before: mv $bin.old $bin && launchctl kickstart -k $agent" >&2
  exit 1
}

if ((${#paths[@]})); then
  step git add -- "${paths[@]}"
  step git commit -m "$msg" -- "${paths[@]}"
else
  echo "uncommitted:"
  git status --short
fi
