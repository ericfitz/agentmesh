#!/usr/bin/env bash
# Self-test for scripts/with-keys.sh. Prints one line per case and a count.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$(cd "$here/.." && pwd)/with-keys.sh"
# shellcheck source=scripts/tests/stat-shim.sh
. "$here/stat-shim.sh"
[[ -f $script ]] || { echo "with-keys.test: $script not found" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

value="wk-selftest-value-$RANDOM$RANDOM"
want_hash=$(printf '%s' "$value" | shasum -a 256 | cut -d' ' -f1)

keys=$tmp/keys
mkdir -m 700 "$keys"
(umask 077 && printf "export TESTKEY='%s'\n" "$value" >"$keys/TESTKEY")
(umask 022 && printf "export WIDEKEY='%s'\n" "$value" >"$keys/WIDEKEY")
chmod 644 "$keys/WIDEKEY"
ln -s "$keys/TESTKEY" "$keys/LINKKEY"
open=$tmp/openkeys
mkdir -m 755 "$open"
cp -p "$keys/TESTKEY" "$open/TESTKEY"
clean=$tmp/clean
mkdir "$clean"
echo "nothing here" >"$clean/a.txt"
dirty=$tmp/dirty
mkdir -p "$dirty/sub"
printf 'prefix %s suffix\n' "$value" >"$dirty/sub/leak.txt"

# Fragments of malformed key files that must never be printed.
fragments=("mfrest-$RANDOM$RANDOM" "spvalue-$RANDOM$RANDOM")
(umask 077 && printf 'export BADSEP=abc;%s\n' "${fragments[0]}" >"$keys/BADSEP")
(umask 077 && printf "export BADSPACE= '%s'\n" "${fragments[1]}" >"$keys/BADSPACE")
(umask 077 && printf "export WRONGNAME='%s'\n" "$value" >"$keys/INHERITED")
(umask 077 && printf "export EMPTYKEY=''\n" >"$keys/EMPTYKEY")
mkdir -m 700 "$keys/DIRKEY"
unreadable=$tmp/unreadable
mkdir "$unreadable"
printf '%s\n' "$value" >"$unreadable/locked.txt"
chmod 000 "$unreadable/locked.txt"
untraversable=$tmp/untraversable
mkdir -p "$untraversable/shut"
chmod 000 "$untraversable/shut"
trap 'chmod 700 "$untraversable/shut" 2>/dev/null; chmod 600 "$unreadable/locked.txt" 2>/dev/null; rm -rf "$tmp"' EXIT

run=0 passed=0 failed=0 failed_names=()
# chmod 000 does not stop root from reading, so those cases are skipped as root.
is_root=0
[[ $(id -u) == 0 ]] && is_root=1
skipped=0
skip() {
	skipped=$((skipped + 1))
	echo "SKIP $1 (running as root: chmod 000 does not block reads)"
}
out=""
rc=0

invoke() {
	set +e
	out=$("$@" 2>&1)
	rc=$?
	set -e
}

result() {
	local name=$1 ok=$2
	run=$((run + 1))
	local sec
	for sec in "$value" "${fragments[@]}"; do
		if [[ $out == *"$sec"* ]]; then ok=0; fi
	done
	if ((ok)); then
		passed=$((passed + 1))
		echo "PASS $name"
	else
		failed=$((failed + 1))
		failed_names+=("$name")
		echo "FAIL $name (exit $rc): $out"
	fi
}

export AGENTMESH_KEYS_SELFTEST=1
export AGENTMESH_KEYS_DIR=$keys
# shellcheck disable=SC2016 # expanded by the inner bash, on purpose
hashcmd=(bash -c 'printf "%s" "$TESTKEY" | shasum -a 256 | cut -d" " -f1')

invoke bash "$script" TESTKEY -- "${hashcmd[@]}"
ok=0; [[ $rc -eq 0 && $out == "$want_hash" ]] && ok=1; result "good file exports the variable" $ok

invoke bash "$script" NOPE -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/NOPE"* ]] && ok=1; result "missing file fails naming the file" $ok

invoke bash "$script" WIDEKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/WIDEKEY"*"644"* ]] && ok=1; result "mode 644 fails naming the file" $ok

invoke bash "$script" LINKKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/LINKKEY"*symlink* ]] && ok=1; result "symlink fails naming the file" $ok

invoke bash "$script" ../x -- true
ok=0; [[ $rc -ne 0 && $out == *"'../x'"* ]] && ok=1; result "name ../x refused" $ok

invoke bash "$script" a/b -- true
ok=0; [[ $rc -ne 0 && $out == *"'a/b'"* ]] && ok=1; result "name a/b refused" $ok

invoke bash "$script" lower -- true
ok=0; [[ $rc -ne 0 && $out == *"'lower'"* ]] && ok=1; result "name lower refused" $ok

AGENTMESH_KEYS_DIR=$open invoke bash "$script" TESTKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$open"*"755"* ]] && ok=1; result "keys directory of mode 755 refused" $ok

invoke bash "$script" --scan "$clean" TESTKEY -- true
ok=0; [[ $rc -eq 0 ]] && ok=1; result "--scan passes on a clean directory" $ok

invoke bash "$script" --scan "$dirty" TESTKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$dirty/sub/leak.txt"*TESTKEY* ]] && ok=1; result "--scan fails naming file and NAME" $ok

invoke bash "$script" BADSEP -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/BADSEP"*"failed to load"* ]] && ok=1; result "malformed file (unquoted separator) fails without printing" $ok

invoke bash "$script" BADSPACE -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/BADSPACE"*"failed to load"* ]] && ok=1; result "malformed file (stray space) fails without printing" $ok

INHERITED="inherited-not-from-file" invoke bash "$script" INHERITED -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/INHERITED"*"INHERITED"* ]] && ok=1; result "inherited value does not hide a file that fails to set it" $ok

invoke bash "$script" EMPTYKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/EMPTYKEY"*"EMPTYKEY"* ]] && ok=1; result "file leaving its variable empty fails" $ok

invoke bash "$script" DIRKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys/DIRKEY"*"not a regular file"* ]] && ok=1; result "key path that is not a regular file fails" $ok

if ((is_root)); then
	skip "--scan fails naming a file it cannot read"
	skip "--scan fails when traversal fails"
else
	invoke bash "$script" --scan "$unreadable" TESTKEY -- true
	ok=0; [[ $rc -ne 0 && $out == *"could not read $unreadable/locked.txt"* ]] && ok=1; result "--scan fails naming a file it cannot read" $ok

	invoke bash "$script" --scan "$untraversable" TESTKEY -- true
	ok=0; [[ $rc -ne 0 && $out == *"$untraversable"*"incomplete"* ]] && ok=1; result "--scan fails when traversal fails" $ok
fi

AGENTMESH_KEYS_SELFTEST='' invoke bash "$script" TESTKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"AGENTMESH_KEYS_DIR"*"AGENTMESH_KEYS_SELFTEST"* ]] && ok=1; result "keys directory override refused outside self-test" $ok

invoke bash -xv "$script" --scan "$clean" TESTKEY -- true
ok=0; [[ $rc -eq 0 ]] && ok=1; result "xtrace and verbose never print the value" $ok

invoke env SHELLOPTS=xtrace bash "$script" TESTKEY -- bash -c 'x=$TESTKEY; echo "${#x}" >/dev/null'
ok=0; [[ $rc -eq 0 ]] && ok=1; result "child bash under inherited xtrace prints no value" $ok

invoke env SHELLOPTS=xtrace bash "$script" --scan "$clean" TESTKEY -- bash -c 'x=$TESTKEY; echo "${#x}" >/dev/null'
ok=0; [[ $rc -eq 0 ]] && ok=1; result "child bash under inherited xtrace prints no value (--scan)" $ok

ln -s "$dirty" "$tmp/dirtylink"
invoke bash "$script" --scan "$tmp/dirtylink" TESTKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$tmp/dirtylink"*symlink* ]] && ok=1; result "--scan refuses a symlinked scan root" $ok

swap=$tmp/swap
mkdir "$swap"
invoke bash "$script" --scan "$swap" TESTKEY -- bash -c 'rmdir "$1" && ln -s "$2" "$1"' _ "$swap" "$dirty"
ok=0; [[ $rc -ne 0 && $out == *"$swap"*symlink* ]] && ok=1; result "--scan refuses a scan root replaced by a symlink" $ok

# stat flavors: the mode and owner probe must work under a GNU-like stat (where
# `stat -f` prints a filesystem report and exits 0) and a BSD-like one, and refuse junk.
for flavor in gnu bsd; do
	mk_stat_shim "$tmp/stat-$flavor" "$flavor"
	PATH="$tmp/stat-$flavor:$PATH" invoke bash "$script" TESTKEY -- "${hashcmd[@]}"
	ok=0; [[ $rc -eq 0 && $out == "$want_hash" ]] && ok=1; result "good file exports the variable under a $flavor-like stat" $ok
	PATH="$tmp/stat-$flavor:$PATH" invoke bash "$script" WIDEKEY -- true
	ok=0; [[ $rc -ne 0 && $out == *"$keys/WIDEKEY"*"644"* ]] && ok=1; result "mode 644 is refused under a $flavor-like stat" $ok
done
mk_stat_shim "$tmp/stat-junk" junk
PATH="$tmp/stat-junk:$PATH" invoke bash "$script" TESTKEY -- true
ok=0; [[ $rc -ne 0 && $out == *"$keys"* ]] && ok=1; result "an unreadable mode is refused naming the path" $ok

echo "$run run, $passed passed, $failed failed, $skipped skipped"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
