#!/usr/bin/env bash
# devstate.sh: the local CI state directory (local CI spec, runner contract).
# Sourced by windows-test.sh and the other runners; defines functions only.
#
#   $AGENTMESH_DEV_STATE, else ${XDG_STATE_HOME:-$HOME/.local/state}/agentmesh-dev
#     logs/<check>/<commit>/   full logs of one run
#     passes/<check>/<commit>  empty file recorded on a pass
#     windows-test.lock        "pid start_epoch" of a running windows-test.sh
#     verify-linux-<commit>.lock  "pid start_epoch" of a running verify-linux.sh
#     gates-selftest.lock.d/pid   PID of a running make pre-push-checks gates-selftest step
#
# Check names: windows-test, verify-linux, gates-selftest, release-preflight.
# The lock functions (devstate_mutex_take, devstate_lock_inspect, devstate_lock_write,
# devstate_lock_release) are the one copy of the lock logic of windows-test.sh and
# verify-linux.sh; their messages are returned in DEVSTATE_ERR so each script keeps its own
# voice. Seam: AGENTMESH_DEV_MUTEX_TRIES (50 tries 0.1 s apart) for the mutex wait.
#
# A check or commit argument that is empty or has a character outside
# [A-Za-z0-9._-] is refused (return 2), so no argument escapes the directory.

# shellcheck disable=SC2034  # DEVSTATE_ERR and DEVSTATE_LOCK_* are read by the sourcing script

# devstate_dir: print the state directory, creating it.
devstate_dir() {
  local d=${AGENTMESH_DEV_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/agentmesh-dev}
  mkdir -p "$d" || return 2
  printf '%s\n' "$d"
}

# _devstate_name_ok NAME...: return 0 when every argument is a safe name.
_devstate_name_ok() {
  local n
  for n in "$@"; do
    case "$n" in
      '' | . | .. | *[!A-Za-z0-9._-]*)
        echo "devstate: invalid name '$n'" >&2
        return 2
        ;;
    esac
  done
}

# devstate_logdir CHECK COMMIT: print <state>/logs/<check>/<commit>, creating it.
devstate_logdir() {
  [ $# -eq 2 ] || { echo "usage: devstate_logdir CHECK COMMIT" >&2; return 2; }
  _devstate_name_ok "$1" "$2" || return 2
  local d
  d=$(devstate_dir) || return 2
  mkdir -p "$d/logs/$1/$2" || return 2
  printf '%s\n' "$d/logs/$1/$2"
}

# devstate_passed CHECK COMMIT: return 0 when a pass is recorded.
devstate_passed() {
  [ $# -eq 2 ] || { echo "usage: devstate_passed CHECK COMMIT" >&2; return 2; }
  _devstate_name_ok "$1" "$2" || return 2
  local d
  d=$(devstate_dir) || return 2
  [ -f "$d/passes/$1/$2" ]
}

# devstate_record_pass CHECK COMMIT: record a pass.
devstate_record_pass() {
  [ $# -eq 2 ] || { echo "usage: devstate_record_pass CHECK COMMIT" >&2; return 2; }
  _devstate_name_ok "$1" "$2" || return 2
  local d
  d=$(devstate_dir) || return 2
  mkdir -p "$d/passes/$1" || return 2
  : >"$d/passes/$1/$2"
}

# devstate_pid_alive PID: return 0 when a process with that PID exists, whoever owns it.
# kill -0 alone fails with EPERM for another user's process, so a miss asks ps.
devstate_pid_alive() {
  kill -0 "$1" 2>/dev/null || ps -p "$1" -o pid= >/dev/null 2>&1
}

# devstate_proc_start_epoch PID: print the epoch second PID started (now minus ps's
# elapsed time, one second resolution); return 1 when it cannot be read.
devstate_proc_start_epoch() {
  local et d=0 h=0 m s a b c
  et=$(ps -p "$1" -o etime= 2>/dev/null | tr -d '[:space:]') || return 1
  [[ $et =~ ^([0-9]+-)?([0-9]+:)?[0-9]+:[0-9]+$ ]] || return 1
  case "$et" in
    *-*)
      d=${et%%-*}
      et=${et#*-}
      ;;
  esac
  IFS=: read -r a b c <<<"$et"
  if [ -n "${c:-}" ]; then h=$a m=$b s=$c; else m=$a s=$b; fi
  echo $(($(date +%s) - ((10#$d * 24 + 10#$h) * 60 + 10#$m) * 60 - 10#$s))
}

# devstate_lock_holder_live PID START_EPOCH: return 0 when PID is the process that wrote
# the lock. A live PID that started after START_EPOCH (beyond the slack of ps's rounding
# and the gap between a process's start and its script's first line) is a reused PID, so the
# lock is stale. When ps cannot give a start time the PID counts as live (refuse, never clear).
devstate_lock_holder_live() {
  devstate_pid_alive "$1" || return 1
  local started
  started=$(devstate_proc_start_epoch "$1") || return 0
  [ "$started" -le $(($2 + 5)) ]
}

# devstate_mutex_take MUTEX_PATH: take the short mutex directory (mkdir is atomic). On a
# timeout return 2 with the message in DEVSTATE_ERR. The caller removes it (rmdir).
devstate_mutex_take() {
  local tries=${AGENTMESH_DEV_MUTEX_TRIES:-50} n=0
  if [[ ! $tries =~ ^[0-9]{1,4}$ ]]; then
    DEVSTATE_ERR="AGENTMESH_DEV_MUTEX_TRIES must be a whole number of at most 4 digits, got '$tries'"
    return 2
  fi
  until mkdir "$1" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt "$tries" ]; then
      DEVSTATE_ERR="cannot take $1 (another run is starting, or a killed run left it: remove the directory if no run is active)"
      return 2
    fi
    sleep 0.1
  done
}

# devstate_lock_inspect LOCKFILE: classify the lock file ("pid start_epoch"). Returns
#   0   no lock file
#   10  stale: the holder is gone or its PID was reused (DEVSTATE_LOCK_PID set)
#   11  live (DEVSTATE_LOCK_PID and DEVSTATE_LOCK_START set)
#   2   not a lock this code wrote (DEVSTATE_ERR set)
# Call it as `rc=0; devstate_lock_inspect F || rc=$?`.
devstate_lock_inspect() {
  [ -e "$1" ] || return 0
  local lock_pid="" lock_start="" extra=""
  read -r lock_pid lock_start extra <"$1" || true
  if [[ ! ${lock_pid:-} =~ ^[1-9][0-9]*$ ]] || [[ ! ${lock_start:-} =~ ^[0-9]+$ ]] || [ -n "${extra:-}" ]; then
    DEVSTATE_ERR="$1 is not a lock this script wrote (want 'pid start_epoch'); remove it if no run is active"
    return 2
  fi
  DEVSTATE_LOCK_PID=$lock_pid
  DEVSTATE_LOCK_START=$lock_start
  if devstate_lock_holder_live "$lock_pid" "$lock_start"; then return 11; fi
  return 10
}

# devstate_lock_write LOCKFILE START_EPOCH: write "$$ START_EPOCH" through a temp file and a rename.
devstate_lock_write() {
  printf '%s %s\n' "$$" "$2" >"$1.tmp.$$" || return 2
  mv "$1.tmp.$$" "$1"
}

# devstate_lock_release LOCKFILE: remove the lock when this process ($$) wrote it.
devstate_lock_release() {
  if [ -f "$1" ] && [ "$(cut -d' ' -f1 "$1" 2>/dev/null)" = "$$" ]; then rm -f "$1"; fi
}

# devstate_stop_child PID [GRACE_SECONDS]: stop a background child of this shell. Sends TERM, polls
# up to GRACE (default 30, else $AGENTMESH_STOP_GRACE) seconds for it to end, then KILL, and waits
# for it. Always returns 0. The bound keeps a child that ignores TERM from holding a cleanup
# trap forever (issue #74); same pattern as the supervisor of scripts/check-gates-selftest.sh.
devstate_stop_child() {
  local pid=${1:-} grace=${2:-${AGENTMESH_STOP_GRACE:-30}} n=0
  [ -n "$pid" ] || return 0
  case "$grace" in '' | *[!0-9]*) grace=30 ;; esac
  kill -TERM "$pid" 2>/dev/null || true
  while kill -0 "$pid" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt $((grace * 10)) ]; then
      kill -KILL "$pid" 2>/dev/null || true
      break
    fi
    sleep 0.1
  done
  wait "$pid" 2>/dev/null || true
  return 0
}
