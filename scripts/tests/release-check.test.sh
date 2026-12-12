#!/usr/bin/env bash
# Self-test for scripts/release-check.sh and scripts/unit-linux.sh. The runner
# has no overrides, so each case runs a disposable copy of the checkout's
# scripts under a temporary HOME, with shims for make, docker and git first on
# PATH. Prints one line per case and a count.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
rc_src=$root/scripts/release-check.sh
ul_src=$root/scripts/unit-linux.sh
# shellcheck source=scripts/tests/stat-shim.sh
. "$root/scripts/tests/stat-shim.sh"
# shellcheck source=scripts/lib/filestat.sh
. "$root/scripts/lib/filestat.sh"
[[ -f $rc_src ]] || { echo "release-check.test: $rc_src not found" >&2; exit 1; }
real_git=$(command -v git)
real_make=$(command -v make)
orig_path=$PATH

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
pass=0
fail=0
result() { # result NAME OK(0|1)
	if [[ $2 -eq 1 ]]; then
		echo "PASS $1"
		pass=$((pass + 1))
	else
		echo "FAIL $1"
		fail=$((fail + 1))
	fi
}

home=$tmp/home
mkdir -p "$home/.keys" "$tmp/shims"
chmod 700 "$home/.keys"
lock=$home/.keys/.agentmesh-release.lock

mk_checkout() { # prints a fake checkout holding a copy of the runner
	local d
	d=$(mktemp -d "$tmp/co.XXXXXX")
	mkdir -p "$d/scripts"
	cp "$rc_src" "$d/scripts/release-check.sh"
	mkdir "$d/scripts/lib"
	cp "$root/scripts/lib/filestat.sh" "$d/scripts/lib/"
	echo "$d"
}

# The make shim records its arguments and what it inherited. The runner clears
# the environment, so the shim reads its controls from files: $tmp/log,
# $tmp/fail (a pattern: matching targets exit 2) and $tmp/block (a pattern: a
# matching target waits for $tmp/release after touching $tmp/started).
cat >"$tmp/shims/make" <<FM
#!/usr/bin/env bash
echo "\$* | goflags=\${GOFLAGS:-} marker=\${RELEASE_TEST_MARKER:-} engine=\${AGENTMESH_API_ENGINE:-}" >>"$tmp/log"
echo "output of \$* RAW-LOG-MARKER"
echo "stderr of \$* RAW-LOG-MARKER" >&2
if [[ -s "$tmp/fail" && "\$*" == *"\$(cat "$tmp/fail")"* ]]; then exit 2; fi
if [[ -s "$tmp/block" && "\$*" == *"\$(cat "$tmp/block")"* ]]; then
	: >"$tmp/started"
	while [[ ! -e "$tmp/release" ]]; do sleep 0.2; done
fi
FM
chmod +x "$tmp/shims/make"
: >"$tmp/fail"
: >"$tmp/block"

# run CHECKOUT [VAR=VALUE...]: runs the runner copy; sets rc and out.
run() {
	local co=$1
	shift
	rc=0
	out=$(env HOME="$home" PATH="$tmp/shims:$orig_path" "$@" bash "$co/scripts/release-check.sh" 2>&1) || rc=$?
}

# All steps pass; the three old overrides, inherited, change nothing.
co=$(mk_checkout)
: >"$tmp/log"
run "$co" RELEASE_TEST_MARKER=leak GOFLAGS=-run=X AGENTMESH_RELEASE_MAKE=/usr/bin/false \
	AGENTMESH_RELEASE_LOCK="$tmp/other-lock" AGENTMESH_RELEASE_OUT="$tmp/other-out"
if [[ $rc -eq 0 ]]; then result "all steps pass: rc 0" 1; else result "all steps pass: rc 0" 0; fi
got=$(sed -E 's/ \| .*//' "$tmp/log" | tr '\n' ';')
want='lint;generate-check;unit;vuln;scripts-test;store-test AGENTMESH_TEST_ENGINES=postgres,oracle;api-test AGENTMESH_API_ENGINE=postgres;api-test AGENTMESH_API_ENGINE=oracle;unit-linux;image;dev-up-test;'
if [[ $got == "$want" ]]; then result "steps run in order, engines as command-line assignments" 1; else result "steps run in order, engines as command-line assignments" 0; fi
if ! grep -q 'marker=leak' "$tmp/log"; then result "the environment is allow-listed (a marker is not inherited)" 1; else result "the environment is allow-listed (a marker is not inherited)" 0; fi
if [[ $(sed -E 's/.*goflags=([^ ]*) .*/\1/' "$tmp/log" | sort -u) == "-count=1" ]]; then result "GOFLAGS is -count=1 whatever the parent set" 1; else result "GOFLAGS is -count=1 whatever the parent set" 0; fi
if [[ ! -e $tmp/other-lock && ! -e $tmp/other-out ]]; then result "inherited AGENTMESH_RELEASE_MAKE, _LOCK and _OUT change nothing" 1; else result "inherited AGENTMESH_RELEASE_MAKE, _LOCK and _OUT change nothing" 0; fi
if [[ $out == *"11 of 11 steps passed"* ]]; then result "the summary counts the steps" 1; else result "the summary counts the steps" 0; fi
if [[ $out != *RAW-LOG-MARKER* ]]; then result "the summary does not carry step output" 1; else result "the summary does not carry step output" 0; fi
out_dir=$co/.local/test-out/release-check
run_dir=$(find "$out_dir" -mindepth 1 -maxdepth 1 -type d | head -n 1)
if [[ -s $run_dir/lint.log && -s $run_dir/dev-up-test.log ]]; then result "each step has its own log inside one fresh run directory" 1; else result "each step has its own log inside one fresh run directory" 0; fi
mode=$(file_mode "$run_dir")
if [[ $mode == 700 ]]; then result "the run directory is mode 700" 1; else result "the run directory is mode 700" 0; fi
if [[ ! -e $lock ]]; then result "the lock is released at the end" 1; else result "the lock is released at the end" 0; fi

run "$co"
if [[ $rc -eq 0 && $(find "$out_dir" -mindepth 1 -maxdepth 1 -type d | wc -l | tr -d ' ') == 2 ]]; then result "a second run passes in another run directory" 1; else result "a second run passes in another run directory" 0; fi

# A failing step: stops, names step, rc, log; prints no log text.
co=$(mk_checkout)
: >"$tmp/log"
echo store-test >"$tmp/fail"
run "$co"
: >"$tmp/fail"
if [[ $rc -ne 0 && $out == *"FAIL store-test (rc=2"*"/store-test.log"* ]]; then result "a failing step fails the run, naming the step, rc and log" 1; else result "a failing step fails the run, naming the step, rc and log" 0; fi
if [[ $out != *RAW-LOG-MARKER* ]]; then result "the failure prints no log text" 1; else result "the failure prints no log text" 0; fi
if ! grep -qE 'unit-linux|image|dev-up-test' "$tmp/log"; then result "no step runs after the failure" 1; else result "no step runs after the failure" 0; fi
if [[ ! -e $lock ]]; then result "the lock is released after a failure" 1; else result "the lock is released after a failure" 0; fi

# Output directories: symlinks, files and group-writable directories are refused; nothing is written through them.
mkdir -p "$tmp/elsewhere"
: >"$tmp/elsewhere/sentinel"
co=$(mk_checkout)
ln -s "$tmp/elsewhere" "$co/.local"
run "$co"
if [[ $rc -ne 0 && $out == *"$co/.local"* ]]; then result "a symlinked .local is refused naming it" 1; else result "a symlinked .local is refused naming it" 0; fi
co=$(mk_checkout)
mkdir -p "$co/.local/test-out"
ln -s "$tmp/elsewhere" "$co/.local/test-out/release-check"
run "$co"
if [[ $rc -ne 0 && $out == *"release-check"* ]]; then result "a symlinked release-check directory is refused" 1; else result "a symlinked release-check directory is refused" 0; fi
if [[ $(ls "$tmp/elsewhere") == sentinel ]]; then result "nothing was written through a symlink" 1; else result "nothing was written through a symlink" 0; fi
co=$(mk_checkout)
mkdir -p "$co/.local/test-out"
: >"$co/.local/test-out/release-check"
run "$co"
if [[ $rc -ne 0 && $out == *"$co/.local/test-out/release-check"* ]]; then result "an output path that is a file is refused naming it" 1; else result "an output path that is a file is refused naming it" 0; fi
co=$(mk_checkout)
mkdir -p "$co/.local/test-out/release-check"
chmod 775 "$co/.local/test-out/release-check"
: >"$co/.local/test-out/release-check/sentinel"
run "$co"
if [[ $rc -ne 0 && $out == *"group- or other-writable"* && $out == *"$co/.local/test-out/release-check"* ]]; then result "a group-writable output parent is refused naming it" 1; else result "a group-writable output parent is refused naming it" 0; fi
if [[ $(ls "$co/.local/test-out/release-check") == sentinel ]]; then result "nothing was written into the group-writable parent" 1; else result "nothing was written into the group-writable parent" 0; fi
co=$(mk_checkout)
mkdir -p "$co/.local"
chmod 757 "$co/.local"
run "$co"
if [[ $rc -ne 0 && $out == *"other-writable"* ]]; then result "an other-writable .local is refused" 1; else result "an other-writable .local is refused" 0; fi
co=$(mk_checkout)
run "$co"
if [[ $rc -eq 0 && -d $co/.local/test-out/release-check ]]; then result "the default output is under .local/test-out/release-check" 1; else result "the default output is under .local/test-out/release-check" 0; fi

# The lock's parent: missing, a symlink or group-writable is refused naming it; the lock is never created there.
co=$(mk_checkout)
rc=0
out=$(env HOME="$tmp/nohome" PATH="$tmp/shims:$orig_path" bash "$co/scripts/release-check.sh" 2>&1) || rc=$?
if [[ $rc -ne 0 && $out == *"$tmp/nohome/.keys"* ]]; then result "a missing lock parent is refused naming it" 1; else result "a missing lock parent is refused naming it" 0; fi
mkdir -p "$tmp/home2" "$tmp/real-keys"
ln -s "$tmp/real-keys" "$tmp/home2/.keys"
rc=0
out=$(env HOME="$tmp/home2" PATH="$tmp/shims:$orig_path" bash "$co/scripts/release-check.sh" 2>&1) || rc=$?
if [[ $rc -ne 0 && $out == *"$tmp/home2/.keys"* && ! -e $tmp/real-keys/.agentmesh-release.lock ]]; then result "a symlinked lock parent is refused naming it" 1; else result "a symlinked lock parent is refused naming it" 0; fi
mkdir -p "$tmp/home3/.keys"
chmod 770 "$tmp/home3/.keys"
rc=0
out=$(env HOME="$tmp/home3" PATH="$tmp/shims:$orig_path" bash "$co/scripts/release-check.sh" 2>&1) || rc=$?
if [[ $rc -ne 0 && $out == *"$tmp/home3/.keys"* && ! -e $tmp/home3/.keys/.agentmesh-release.lock ]]; then result "a group-writable lock parent is refused naming it" 1; else result "a group-writable lock parent is refused naming it" 0; fi

# stat probing: a GNU-like and a BSD-like stat both refuse a group-writable output parent; junk is refused.
for flavor in gnu bsd; do
	mk_stat_shim "$tmp/stat-$flavor" "$flavor"
	co=$(mk_checkout)
	mkdir -p "$co/.local/test-out/release-check"
	chmod 775 "$co/.local/test-out/release-check"
	rc=0
	out=$(env HOME="$home" PATH="$tmp/stat-$flavor:$tmp/shims:$orig_path" bash "$co/scripts/release-check.sh" 2>&1) || rc=$?
	if [[ $rc -ne 0 && $out == *"group- or other-writable"* ]]; then result "a group-writable parent is refused under a $flavor-like stat" 1; else result "a group-writable parent is refused under a $flavor-like stat" 0; fi
	chmod 700 "$co/.local/test-out/release-check"
	rc=0
	out=$(env HOME="$home" PATH="$tmp/stat-$flavor:$tmp/shims:$orig_path" bash "$co/scripts/release-check.sh" 2>&1) || rc=$?
	if [[ $rc -eq 0 ]]; then result "a private parent passes under a $flavor-like stat" 1; else result "a private parent passes under a $flavor-like stat" 0; fi
done
mk_stat_shim "$tmp/stat-junk" junk
co=$(mk_checkout)
: >"$tmp/log"
rc=0
out=$(env HOME="$home" PATH="$tmp/stat-junk:$tmp/shims:$orig_path" bash "$co/scripts/release-check.sh" 2>&1) || rc=$?
if [[ $rc -ne 0 && $out == *"$co/.local"* && ! -s $tmp/log && ! -e $lock ]]; then result "an unreadable mode is refused naming the path, before the lock or any step" 1; else result "an unreadable mode is refused naming the path, before the lock or any step" 0; fi

# The lock is per user, whatever the checkout.
co1=$(mk_checkout)
co2=$(mk_checkout)
: >"$tmp/log"
rm -f "$tmp/started" "$tmp/release"
echo unit >"$tmp/block"
env HOME="$home" PATH="$tmp/shims:$orig_path" bash "$co1/scripts/release-check.sh" >"$tmp/first.out" 2>&1 &
bg=$!
for _ in $(seq 1 100); do [[ -e $tmp/started ]] && break; sleep 0.1; done
: >"$tmp/block"
run "$co2"
if [[ $rc -ne 0 && $out == *"$lock"* ]]; then result "a second run in another checkout is refused naming the lock" 1; else result "a second run in another checkout is refused naming the lock" 0; fi
if [[ -d $lock ]]; then result "the held lock is not taken over" 1; else result "the held lock is not taken over" 0; fi
: >"$tmp/release"
wait "$bg" || true
if [[ ! -e $lock ]] && grep -q 'steps passed' "$tmp/first.out"; then result "the first run finished and released the lock" 1; else result "the first run finished and released the lock" 0; fi

# The old overrides, set, change nothing while the lock is held.
co=$(mk_checkout)
: >"$tmp/log"
rm -f "$tmp/started" "$tmp/release"
echo unit >"$tmp/block"
env HOME="$home" PATH="$tmp/shims:$orig_path" AGENTMESH_RELEASE_LOCK="$tmp/other-lock2" AGENTMESH_RELEASE_OUT="$tmp/other-out2" \
	AGENTMESH_RELEASE_MAKE=/usr/bin/false bash "$co/scripts/release-check.sh" >"$tmp/ov.out" 2>&1 &
bg=$!
for _ in $(seq 1 100); do [[ -e $tmp/started ]] && break; sleep 0.1; done
if [[ -d $lock && ! -e $tmp/other-lock2 && ! -e $tmp/other-out2 && -d $co/.local/test-out/release-check ]]; then result "while the lock is held, inherited overrides changed nothing" 1; else result "while the lock is held, inherited overrides changed nothing" 0; fi
: >"$tmp/block"
: >"$tmp/release"
wait "$bg" || true

# HUP ends the run and releases the lock.
co=$(mk_checkout)
: >"$tmp/log"
rm -f "$tmp/started" "$tmp/release"
echo unit >"$tmp/block"
env HOME="$home" PATH="$tmp/shims:$orig_path" bash "$co/scripts/release-check.sh" >"$tmp/hup.out" 2>&1 &
bg=$!
for _ in $(seq 1 100); do [[ -e $tmp/started ]] && break; sleep 0.1; done
# bash runs a trap after the foreground step ends: let the blocked step finish.
kill -HUP "$bg"
sleep 1
# The step is still running: the runner must not abandon it, so the lock stays held.
held_during=0
if [[ -d $lock ]] && kill -0 "$bg" 2>/dev/null; then held_during=1; fi
: >"$tmp/block"
: >"$tmp/release"
rc=0
wait "$bg" || rc=$?
if [[ $held_during -eq 1 ]]; then result "after a HUP the lock stays held while a step still runs" 1; else result "after a HUP the lock stays held while a step still runs" 0; fi
if [[ $rc -eq 129 && ! -e $lock && $(grep -c . "$tmp/log") -lt 11 ]]; then result "a HUP ends the run after the step and releases the lock" 1; else result "a HUP ends the run after the step and releases the lock" 0; fi

# A real make on a stand-in Makefile: nothing inherited changes what a step selects.
co=$(mk_checkout)
cat >"$co/Makefile" <<MK
REC := $tmp/record
export AGENTMESH_TEST_ENGINES ?= postgres,oracle
STORE_PKGS ?= default-pkgs
release-check:
	scripts/release-check.sh
lint generate-check unit vuln scripts-test unit-linux image dev-up-test:
	@echo "\$@ goflags=\$(GOFLAGS) pkgs=\$(STORE_PKGS)" >>\$(REC)
store-test:
	@echo "store-test engines=\$(AGENTMESH_TEST_ENGINES) pkgs=\$(STORE_PKGS) goflags=\$(GOFLAGS)" >>\$(REC)
api-test:
	@echo "api-test engine=\$(AGENTMESH_API_ENGINE) goflags=\$(GOFLAGS)" >>\$(REC)
MK
: >"$tmp/record"
rc=0
out=$(cd "$co" && env HOME="$home" PATH="$orig_path" GOFLAGS=-run=X STORE_PKGS=./nowhere \
	AGENTMESH_TEST_ENGINES=postgres AGENTMESH_API_ENGINE=postgres "$real_make" release-check AGENTMESH_API_ENGINE=postgres STORE_PKGS=./nowhere 2>&1) || rc=$?
if [[ $rc -eq 0 ]]; then result "the real make run passes" 1; else result "the real make run passes" 0; fi
if grep -Fxq 'api-test engine=oracle goflags=-count=1' "$tmp/record"; then result "the Oracle step selects oracle despite a parent override" 1; else result "the Oracle step selects oracle despite a parent override" 0; fi
if grep -Fxq 'api-test engine=postgres goflags=-count=1' "$tmp/record"; then result "the Postgres API step selects postgres" 1; else result "the Postgres API step selects postgres" 0; fi
if grep -Fxq 'store-test engines=postgres,oracle pkgs=default-pkgs goflags=-count=1' "$tmp/record"; then result "the store step selects both engines and its default packages despite STORE_PKGS and GOFLAGS" 1; else result "the store step selects both engines and its default packages despite STORE_PKGS and GOFLAGS" 0; fi
if grep -Fxq 'unit goflags=-count=1 pkgs=default-pkgs' "$tmp/record"; then result "a parent GOFLAGS does not narrow another step" 1; else result "a parent GOFLAGS does not narrow another step" 0; fi

# unit-linux, in a disposable git repository holding copies of what it needs.
mk_ulrepo() { # prints a repo with unit-linux.sh, docker-endpoint.sh and the Dockerfile committed
	local d
	d=$(mktemp -d "$tmp/ul.XXXXXX")
	mkdir -p "$d/scripts" "$d/deploy" "$d/pkg"
	cp "$ul_src" "$d/scripts/unit-linux.sh"
	cp "$root/scripts/docker-endpoint.sh" "$d/scripts/"
	cp "$root/deploy/Dockerfile" "$d/deploy/"
	printf '.local/\nignored-marker\n' >"$d/.gitignore"
	echo one >"$d/pkg/a.go"
	echo two >"$d/pkg/gone.go"
	echo three >"$d/pkg/swapped"
	"$real_git" -C "$d" init -q
	"$real_git" -C "$d" config user.email t@example.invalid
	"$real_git" -C "$d" config user.name t
	"$real_git" -C "$d" add -A
	"$real_git" -C "$d" commit -qm base
	echo "$d"
}
ulrun() { # ulrun REPO [ARGS...]: runs the repo's copy with the shims first on PATH
	local r=$1
	shift
	rc=0
	out=$(env HOME="$home" DOCKER_HOST=unix:///nonexistent.sock PATH="$tmp/shims:$orig_path" "${ul_bash:-bash}" "$r/scripts/unit-linux.sh" "$@" 2>&1) || rc=$?
}

want_img=$(sed -nE 's/^FROM (golang:[^ ]+@sha256:[0-9a-f]{64}) AS build$/\1/p' "$root/deploy/Dockerfile")
ul=$(mk_ulrepo)
ulrun "$ul" --print-image
if [[ -n $want_img && $out == "$want_img" ]]; then result "unit-linux uses the Dockerfile's pinned Go image" 1; else result "unit-linux uses the Dockerfile's pinned Go image" 0; fi
printf 'FROM golang:1.27 AS build\n' >"$ul/deploy/Dockerfile"
ulrun "$ul" --print-image
if [[ $rc -ne 0 && $out == *"deploy/Dockerfile"* ]]; then result "unit-linux refuses an unpinned base image naming the file" 1; else result "unit-linux refuses an unpinned base image naming the file" 0; fi
ulrun "$ul" --bogus
if [[ $rc -ne 0 && $out == *"--bogus"* ]]; then result "unit-linux refuses an unknown argument naming it" 1; else result "unit-linux refuses an unknown argument naming it" 0; fi

# The docker shim records its arguments, one per line.
cat >"$tmp/shims/docker" <<DK
#!/usr/bin/env bash
printf '%s\n' "\$@" >>"$tmp/docker.args"
exit 0
DK
chmod +x "$tmp/shims/docker"

# The snapshot (git archive of a temporary-index tree).
ul=$(mk_ulrepo)
echo changed >"$ul/pkg/a.go"
echo new >"$ul/pkg/new.go"
rm "$ul/pkg/gone.go"
mkdir -p "$ul/.local"
echo SECRET-MARKER >"$ul/.local/marker"
# a tracked file replaced by a directory that holds an ignored file
rm "$ul/pkg/swapped"
mkdir -p "$ul/pkg/swapped"
echo IGNORED >"$ul/pkg/swapped/ignored-marker"
# an untracked nested repository with an ignored marker, and a symlink out
mkdir -p "$ul/nested"
"$real_git" -C "$ul/nested" init -q
echo IGNORED >"$ul/nested/ignored-marker"
echo inner >"$ul/nested/file"
"$real_git" -C "$ul/nested" add file
"$real_git" -C "$ul/nested" -c user.email=t@example.invalid -c user.name=t commit -qm inner
# a submodule: a gitlink in the index, with a .git and an ignored marker inside
sub=$tmp/subsrc
mkdir -p "$sub"
"$real_git" -C "$sub" init -q
"$real_git" -C "$sub" config user.email t@example.invalid
"$real_git" -C "$sub" config user.name t
echo s >"$sub/s"
"$real_git" -C "$sub" add -A
"$real_git" -C "$sub" commit -qm sub
"$real_git" -C "$ul" -c protocol.file.allow=always submodule add -q "$sub" subm
echo IGNORED >"$ul/subm/ignored-marker"
snap=$tmp/snap
ulrun "$ul" --snapshot "$snap"
made=0
if [[ $rc -eq 0 && -d $snap ]]; then made=1; fi
result "the snapshot is made" $made
# the "omits" cases are only true when a snapshot was made and holds the tracked files
holds=0
if [[ $made -eq 1 && -f $snap/scripts/unit-linux.sh && -f $snap/pkg/new.go ]]; then holds=1; fi
omit() { # omit NAME PATH: PATH is absent from a snapshot that was made
	if [[ $holds -eq 1 && ! -e $snap/$2 && ! -L $snap/$2 ]]; then result "$1" 1; else result "$1" 0; fi
}
if [[ $holds -eq 1 && $(cat "$snap/pkg/a.go") == changed ]]; then result "the snapshot holds a modified tracked file as modified" 1; else result "the snapshot holds a modified tracked file as modified" 0; fi
if [[ $holds -eq 1 && -f $snap/pkg/new.go ]]; then result "the snapshot holds a new untracked file" 1; else result "the snapshot holds a new untracked file" 0; fi
omit "the snapshot omits a deleted file" pkg/gone.go
omit "the snapshot omits an ignored directory (.local)" .local
omit "the snapshot omits .git" .git
omit "the snapshot omits an ignored file under a path that was a tracked file" pkg/swapped/ignored-marker
omit "the snapshot omits an untracked nested repository's ignored marker" nested/ignored-marker
omit "the snapshot omits an untracked nested repository's .git" nested/.git
omit "the snapshot omits a submodule's ignored marker" subm/ignored-marker
omit "the snapshot omits a submodule's .git" subm/.git

# The snapshot writes nothing to the repository's object store.
ul=$(mk_ulrepo)
echo harmless >"$ul/pkg/harmless-new.go"
before=$(find "$ul/.git/objects" -type f | sort | tr '\n' ' ')
ulrun "$ul" --snapshot "$tmp/snap-objects"
after=$(find "$ul/.git/objects" -type f | sort | tr '\n' ' ')
if [[ $rc -eq 0 && -f $tmp/snap-objects/pkg/harmless-new.go && $before == "$after" ]]; then result "the snapshot leaves the repository's object store unchanged" 1; else result "the snapshot leaves the repository's object store unchanged" 0; fi

# Inherited git redirects do not steer the snapshot.
ul=$(mk_ulrepo)
rc=0
out=$(env HOME="$home" DOCKER_HOST=unix:///nonexistent.sock PATH="$tmp/shims:$orig_path" GIT_DIR="$tmp/nowhere" GIT_INDEX_FILE="$tmp/nowhere-index" \
	GIT_WORK_TREE="$tmp/nowhere-tree" GIT_OBJECT_DIRECTORY="$tmp/nowhere-objects" bash "$ul/scripts/unit-linux.sh" --snapshot "$tmp/snap-env" 2>&1) || rc=$?
if [[ $rc -eq 0 && -f $tmp/snap-env/pkg/a.go && ! -e $tmp/nowhere-index && ! -e $tmp/nowhere ]]; then result "inherited GIT_DIR, GIT_INDEX_FILE, GIT_WORK_TREE and GIT_OBJECT_DIRECTORY are ignored" 1; else result "inherited GIT_DIR, GIT_INDEX_FILE, GIT_WORK_TREE and GIT_OBJECT_DIRECTORY are ignored" 0; fi

# Tracked membership follows the real index: a staged removal with the file kept and ignored stays out.
ul=$(mk_ulrepo)
"$real_git" -C "$ul" rm -q --cached pkg/a.go
echo "pkg/a.go" >>"$ul/.gitignore"
ulrun "$ul" --snapshot "$tmp/snap-index"
if [[ $rc -eq 0 && -f $tmp/snap-index/scripts/unit-linux.sh && ! -e $tmp/snap-index/pkg/a.go ]]; then result "a file whose removal is staged (kept and ignored) is not in the snapshot" 1; else result "a file whose removal is staged (kept and ignored) is not in the snapshot" 0; fi

# export-ignore would drop a file silently: the run fails instead.
ul=$(mk_ulrepo)
echo "pkg/a.go export-ignore" >"$ul/.gitattributes"
: >"$tmp/docker.args"
ulrun "$ul"
if [[ $rc -ne 0 && $out == *"pkg/a.go"* && ! -s $tmp/docker.args ]]; then result "an export-ignore file fails the snapshot naming it, before docker" 1; else result "an export-ignore file fails the snapshot naming it, before docker" 0; fi

# A real index that git add -A in a temporary copy could not mirror is refused
# (never silently misread): assume-unchanged and skip-worktree entries, a split
# index, and an unmerged one. Each is refused naming what is wrong, before docker.
refused_ul() { # refused_ul NAME REPO WORD...: ulrun REPO fails, names each WORD, and docker never ran
	local name=$1 r=$2 w ok=1
	shift 2
	: >"$tmp/docker.args"
	ulrun "$r"
	[[ $rc -ne 0 && ! -s $tmp/docker.args ]] || ok=0
	for w in "$@"; do [[ $out == *"$w"* ]] || ok=0; done
	result "$name" $ok
}
ul=$(mk_ulrepo)
"$real_git" -C "$ul" update-index --assume-unchanged pkg/a.go
echo edited-but-hidden >"$ul/pkg/a.go"
refused_ul "an assume-unchanged entry is refused naming the path, before docker" "$ul" pkg/a.go assume-unchanged
ul=$(mk_ulrepo)
"$real_git" -C "$ul" update-index --skip-worktree pkg/a.go
refused_ul "a skip-worktree entry is refused naming the path, before docker" "$ul" pkg/a.go skip-worktree
ul=$(mk_ulrepo)
"$real_git" -C "$ul" config core.splitIndex true
"$real_git" -C "$ul" update-index --split-index
echo edited >"$ul/pkg/a.go"
gitdir_before=$(cd "$ul/.git" && find . | sort | tr '\n' ' ')
refused_ul "a split index is refused, before docker" "$ul" "split"
gitdir_after=$(cd "$ul/.git" && find . | sort | tr '\n' ' ')
if [[ $gitdir_before == "$gitdir_after" ]]; then result "a split-index repository's git directory is unchanged by the refusal (no new sharedindex)" 1; else result "a split-index repository's git directory is unchanged by the refusal (no new sharedindex)" 0; fi
ulrun "$ul" --snapshot "$tmp/snap-split"
gitdir_after=$(cd "$ul/.git" && find . | sort | tr '\n' ' ')
if [[ $rc -ne 0 && ! -e $tmp/snap-split && $gitdir_before == "$gitdir_after" ]]; then result "--snapshot of a split-index repository is refused and leaves the git directory unchanged" 1; else result "--snapshot of a split-index repository is refused and leaves the git directory unchanged" 0; fi
ul=$(mk_ulrepo)
blob=$("$real_git" -C "$ul" hash-object -w "$ul/pkg/a.go")
printf '0 0000000000000000000000000000000000000000\tpkg/a.go\n100644 %s 2\tpkg/a.go\n100644 %s 3\tpkg/a.go\n' "$blob" "$blob" | "$real_git" -C "$ul" update-index --index-info
refused_ul "an unmerged index is refused naming the path, before docker" "$ul" pkg/a.go unmerged

# Split mode that is off is not refused, whatever a stale sharedindex.* file says.
ul=$(mk_ulrepo)
"$real_git" -C "$ul" config core.splitIndex true
"$real_git" -C "$ul" update-index --split-index
"$real_git" -C "$ul" config core.splitIndex false
"$real_git" -C "$ul" update-index --no-split-index
: >"$ul/.git/sharedindex.0000000000000000000000000000000000000000"
echo edited-after-split >"$ul/pkg/a.go"
ulrun "$ul" --snapshot "$tmp/snap-stale"
if [[ $rc -eq 0 && $(cat "$tmp/snap-stale/pkg/a.go" 2>/dev/null) == edited-after-split ]]; then result "a repository whose split mode is off, with a stale sharedindex file, snapshots" 1; else result "a repository whose split mode is off, with a stale sharedindex file, snapshots" 0; fi

# An active split index is found by asking git, not by a name pattern: a
# repository under a directory named with [ and * is refused too (the config
# is unset here, so only the index itself shows the split).
ul=$(mk_ulrepo)
"$real_git" -C "$ul" config core.splitIndex true
"$real_git" -C "$ul" update-index --split-index
"$real_git" -C "$ul" config --unset core.splitIndex
echo edited >"$ul/pkg/a.go"
weird="$tmp/we[a-z]*x"
mv "$ul" "$weird"
gitdir_before=$(cd "$weird/.git" && find . | sort | tr '\n' ' ')
ulrun "$weird" --snapshot "$tmp/snap-weird"
gitdir_after=$(cd "$weird/.git" && find . | sort | tr '\n' ' ')
if [[ $rc -ne 0 && $out == *split* && ! -e $tmp/snap-weird && $gitdir_before == "$gitdir_after" ]]; then result "a split index under a directory named with [ and * is refused and leaves the git directory unchanged" 1; else result "a split index under a directory named with [ and * is refused and leaves the git directory unchanged" 0; fi

# A malformed core.splitIndex is refused.
ul=$(mk_ulrepo)
"$real_git" -C "$ul" config core.splitIndex banana
refused_ul "a malformed core.splitIndex is refused naming it, before docker" "$ul" core.splitIndex

# The recovery advice in the diagnostic works when followed.
ul=$(mk_ulrepo)
"$real_git" -C "$ul" config core.splitIndex true
"$real_git" -C "$ul" update-index --split-index
ulrun "$ul" --snapshot "$tmp/snap-advice"
first_rc=$rc
advice=$(printf '%s\n' "$out" | sed -n 's/.*Run: //p')
if [[ $first_rc -ne 0 && $advice == "git config core.splitIndex false && git update-index --no-split-index"* ]]; then
	(cd "$ul" && env PATH="$orig_path" "$real_git" config core.splitIndex false && "$real_git" update-index --no-split-index)
	ulrun "$ul" --snapshot "$tmp/snap-advice"
	if [[ $rc -eq 0 && -d $tmp/snap-advice ]]; then result "following the split-index advice makes the snapshot succeed" 1; else result "following the split-index advice makes the snapshot succeed" 0; fi
else
	result "following the split-index advice makes the snapshot succeed" 0
fi

# Records are NUL-delimited: a tracked name holding a newline and then "S sample"
# is not a skip-worktree entry.
ul=$(mk_ulrepo)
nl_name=$'tricky\nS sample'
printf 'x\n' >"$ul/$nl_name"
"$real_git" -C "$ul" add -A
ulrun "$ul" --snapshot "$tmp/snap-newline"
if [[ $rc -eq 0 && -f "$tmp/snap-newline/$nl_name" ]]; then result "a tracked name with a newline then 'S sample' is not refused" 1; else result "a tracked name with a newline then 'S sample' is not refused" 0; fi

# Thousands of hidden entries: refused, five paths named, no early pipe close.
ul=$(mk_ulrepo)
mkdir "$ul/many"
for i in $(seq 1 3000); do echo "$i" >"$ul/many/f$i"; done
"$real_git" -C "$ul" add -A
"$real_git" -C "$ul" -c user.email=t@example.invalid -c user.name=t commit -qm many
"$real_git" -C "$ul" ls-files -z -- many | xargs -0 "$real_git" -C "$ul" update-index --assume-unchanged
: >"$tmp/docker.args"
ulrun "$ul"
named=$(printf '%s\n' "$out" | { grep -o 'many/f[0-9]*' || true; } | wc -l | tr -d ' ')
if [[ $rc -ne 0 && $named -eq 5 && ! -s $tmp/docker.args ]]; then result "3000 assume-unchanged entries are refused naming five paths" 1; else result "3000 assume-unchanged entries are refused naming five paths ($named named)" 0; fi

# No fsmonitor daemon starts in the source repository.
ul=$(mk_ulrepo)
"$real_git" -C "$ul" config core.fsmonitor true
ulrun "$ul" --snapshot "$tmp/snap-fsm"
fsm=$(find "$ul/.git" -name 'fsmonitor--daemon*' | head -n 1)
"$real_git" -C "$ul" -c core.fsmonitor=true fsmonitor--daemon stop >/dev/null 2>&1 || true
if [[ $rc -eq 0 && -z $fsm ]]; then result "core.fsmonitor=true in the source repository starts no fsmonitor daemon" 1; else result "core.fsmonitor=true in the source repository starts no fsmonitor daemon ($fsm)" 0; fi

# No repository hook runs (the temporary index's git add fires post-index-change).
ul=$(mk_ulrepo)
mkdir -p "$ul/.git/hooks"
printf '#!/bin/sh\ntouch "%s"\n' "$tmp/hook-ran" >"$ul/.git/hooks/post-index-change"
chmod +x "$ul/.git/hooks/post-index-change"
rm -f "$tmp/hook-ran"
ulrun "$ul" --snapshot "$tmp/snap-hook"
if [[ $rc -eq 0 && ! -e $tmp/hook-ran ]]; then result "a post-index-change hook in the source repository does not run" 1; else result "a post-index-change hook in the source repository does not run (rc=$rc)" 0; fi

# The flag check reads only lowercase and S tags under any bash and locale:
# bash 3.2 (macOS /bin/bash) matches [a-z] against uppercase in UTF-8.
if [[ -x /bin/bash ]] && [[ $(/bin/bash -c 'echo ${BASH_VERSINFO[0]}') -lt 4 ]]; then
	ul=$(mk_ulrepo)
	ul_bash=/bin/bash LC_ALL=en_US.UTF-8 ulrun "$ul" --snapshot "$tmp/snap-b32"
	if [[ $rc -eq 0 ]]; then result "a clean repository snapshots under bash 3.2 in a UTF-8 locale" 1; else result "a clean repository snapshots under bash 3.2 in a UTF-8 locale ($out)" 0; fi
fi

# A git failure stops the run before docker is called.
cat >"$tmp/shims/git" <<GT
#!/usr/bin/env bash
mode=\$(cat "$tmp/gitfail" 2>/dev/null || true)
case "\$mode:\$*" in
add:*" add "*|write-tree:*" write-tree"*|ls-tree:*" ls-tree "*) echo "git shim: failing" >&2; exit 1 ;;
archive:*" archive "*) "$real_git" "\$@"; exit 1 ;;
esac
exec "$real_git" "\$@"
GT
chmod +x "$tmp/shims/git"
for m in add write-tree ls-tree archive; do
	ul=$(mk_ulrepo)
	: >"$tmp/docker.args"
	echo "$m" >"$tmp/gitfail"
	ulrun "$ul"
	: >"$tmp/gitfail"
	if [[ $rc -ne 0 && ! -s $tmp/docker.args ]]; then result "a failing git $m stops unit-linux before docker runs" 1; else result "a failing git $m stops unit-linux before docker runs" 0; fi
done

# The docker flags: the exact argument list (a flag added or changed fails).
ul=$(mk_ulrepo)
: >"$tmp/docker.args"
ulrun "$ul"
want_args=$(cat <<WANT
run
--rm
--user
$(id -u):$(id -g)
--cap-drop
ALL
--security-opt
no-new-privileges:true
--mount
SNAPSHOT-MOUNT
--tmpfs
/tmp:rw,exec,size=4g,mode=1777
-e
HOME=/tmp
-e
GOCACHE=/tmp/gocache
-e
GOMODCACHE=/tmp/gomod
-e
GOFLAGS=-buildvcs=false
-e
CGO_ENABLED=0
-w
/src
$want_img
go
test
-count=1
./...
WANT
)
got_args=$(sed -E 's|^type=bind,source=[^,]*/src,target=/src,readonly$|SNAPSHOT-MOUNT|' "$tmp/docker.args")
if [[ $rc -eq 0 && $got_args == "$want_args" ]]; then result "docker gets exactly the expected argument list" 1; else result "docker gets exactly the expected argument list" 0; fi
if ! grep -Fq -- "source=$ul," "$tmp/docker.args"; then result "the checkout itself is not mounted" 1; else result "the checkout itself is not mounted" 0; fi

echo "release-check.test: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
