#!/usr/bin/env bash
# Self-test for scripts/lib/filestat.sh. Real files under the host's native
# stat; a GNU-like and a BSD-like stat shim on PATH, each translating to the
# host's native syntax (scripts/tests/stat-shim.sh), so the test passes on
# macOS and Linux; a junk stat and a missing path are refused. Prints one line
# per case and a count.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
lib="$(cd "$here/.." && pwd)/lib/filestat.sh"
[[ -f $lib ]] || { echo "filestat.test: $lib not found" >&2; exit 1; }
# shellcheck source=scripts/tests/stat-shim.sh
. "$here/stat-shim.sh"
# shellcheck source=scripts/lib/filestat.sh
. "$lib"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
orig_path=$PATH
uid=$(id -u)
run=0 passed=0 failed=0 failed_names=()
result() { # result NAME OK(0|1)
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1))
		echo "PASS $1"
	else
		failed=$((failed + 1))
		failed_names+=("$1")
		echo "FAIL $1"
	fi
}

for m in 600 700 755 775; do
	f=$tmp/f$m
	: >"$f"
	chmod "$m" "$f"
	d=$tmp/d$m
	mkdir "$d"
	chmod "$m" "$d"
	for flavor in native gnu bsd; do
		if [[ $flavor == native ]]; then
			PATH=$orig_path
		else
			PATH=$orig_path # the shim's native stat is the real one, not a previous shim
			mk_stat_shim "$tmp/shim-$flavor" "$flavor"
			PATH=$tmp/shim-$flavor:$orig_path
		fi
		ok=0
		[[ $(file_mode "$f") == "$m" && $(file_mode "$d") == "$m" ]] && ok=1
		result "file_mode of a $m file and directory under the $flavor stat" $ok
		ok=0
		[[ $(file_mode_owner "$f") == "$m $uid" && $(file_mode_owner "$d") == "$m $uid" ]] && ok=1
		result "file_mode_owner of a $m file and directory under the $flavor stat" $ok
	done
done
PATH=$orig_path

# A symlink is described itself, never followed (a link's own mode is 755 or 777).
ln -s "$tmp/f600" "$tmp/link"
chmod 600 "$tmp/f600"
ok=0
if tm=$(file_mode "$tmp/f600") && lm=$(file_mode "$tmp/link") && [[ $lm =~ ^[0-7]{3,4}$ ]]; then
	[[ $tm == 600 && $lm != 600 ]] && ok=1
fi
result "a symlink answers for the link itself, not its target" $ok

# Junk output (exit 0, not a mode) is refused naming the path, with a nonzero status.
PATH=$orig_path
mk_stat_shim "$tmp/shim-junk" junk
PATH=$tmp/shim-junk:$orig_path
for fn in file_mode file_mode_owner; do
	rc=0
	err=$("$fn" "$tmp/f600" 2>&1 >/dev/null) || rc=$?
	ok=0
	[[ $rc -ne 0 && $err == *"$tmp/f600"* ]] && ok=1
	out=$("$fn" "$tmp/f600" 2>/dev/null) || true
	[[ -z $out ]] || ok=0
	result "$fn refuses a junk stat naming the path, printing no result" $ok
done
PATH=$orig_path

# A missing path is refused naming it; an empty argument is refused.
for fn in file_mode file_mode_owner; do
	rc=0
	err=$("$fn" "$tmp/absent" 2>&1 >/dev/null) || rc=$?
	ok=0
	[[ $rc -ne 0 && $err == *"$tmp/absent"* ]] && ok=1
	result "$fn refuses a missing path naming it" $ok
	rc=0
	"$fn" "" >/dev/null 2>&1 || rc=$?
	ok=0
	((rc != 0)) && ok=1
	result "$fn refuses an empty path" $ok
done

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
