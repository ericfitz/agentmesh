#!/usr/bin/env bash
# Self-test for scripts/public-scan.sh. Prints one line per case and a count.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/public-scan.sh"
[[ -f $script ]] || { echo "public-scan.test: $script not found" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

bash_flags=()
scan_path=$PATH
# chmod 000 does not stop root from reading, so those cases are skipped as root.
is_root=0
[[ $(id -u) == 0 ]] && is_root=1
skipped=0
skip() {
	skipped=$((skipped + 1))
	echo "SKIP $1 (running as root: chmod 000 does not block reads)"
}
run=0 passed=0 failed=0 failed_names=()
out="" rc=0 repo="" secret=""

# new_repo: a fresh temporary repository named pscanrepo<random>, with one clean tracked file.
new_repo() {
	repo=$tmp/pscanrepo$RANDOM$RANDOM
	mkdir -p "$repo/.local"
	git -C "$repo" init -q
	printf '.local/\nignored.txt\n' >"$repo/.gitignore"
	echo "a clean line" >"$repo/clean.txt"
	git -C "$repo" add .gitignore clean.txt
}

scan() {
	set +e
	out=$(cd "$repo" && PATH="$scan_path" bash "${bash_flags[@]}" "$script" 2>&1)
	rc=$?
	set -e
}

result() {
	local name=$1 ok=$2
	run=$((run + 1))
	if [[ -n $secret && $out == *"$secret"* ]]; then ok=0; fi
	if ((ok)); then
		passed=$((passed + 1))
		echo "PASS $name"
	else
		failed=$((failed + 1))
		failed_names+=("$name")
		echo "FAIL $name (exit $rc): $out"
	fi
}

# tracked_hit NAME TEXT: TEXT on line 2 of a tracked file must fail naming file and line 2.
tracked_hit() {
	new_repo
	printf 'first line\nsee %s here\n' "$2" >"$repo/doc.md"
	git -C "$repo" add doc.md
	scan
	local ok=0
	[[ $rc -ne 0 && $out == *"doc.md:2:"* ]] && ok=1
	result "$1" $ok
}

new_repo
scan
ok=0; [[ $rc -eq 0 ]] && ok=1; result "clean tree passes" $ok

tracked_hit "OCID prefix fails naming file and line" "ocid1.tenancy.oc1..aaaa"
tracked_hit "Oracle cloud host suffix fails naming file and line" "db.adb.example.oraclecloud.com"
tracked_hit "OCI region identifier fails naming file and line" "region ab-cityname-1 used"
tracked_hit "macOS home directory path fails naming file and line" "/Users/someone/x"
tracked_hit "Linux home directory path fails naming file and line" "/home/someone/x"

new_repo
secret="Fixturecompartmentzz"
printf '{"compartment_name":"%s"}\n' "$secret" >"$repo/.local/test-adb.json"
printf 'notes\nthe %s compartment\n' "$secret" >"$repo/untracked.txt"
scan
ok=0; [[ $rc -ne 0 && $out == *"untracked.txt:2:"*compartment_name* ]] && ok=1
result "fixture value in an untracked file fails without being printed" $ok
secret=""

new_repo
secret="Identityvaluezz1"
printf '{"oracle":{"identity_value":"%s"},"postgres":{}}\n' "$secret" >"$repo/.local/test-db.json"
printf 'notes\nconnected to %s here\n' "$secret" >"$repo/untracked.txt"
scan
ok=0; [[ $rc -ne 0 && $out == *"untracked.txt:2:"*identity_value* && $out != *"$secret"* ]] && ok=1
result "the copy's identity_value in an untracked file fails without being printed" $ok
secret=""

new_repo
printf '{"postgres":{}}\n' >"$repo/.local/test-db.json"
scan
ok=0; [[ $rc -eq 0 && $out == *"no identity_value"* ]] && ok=1
result "a copy without identity_value passes" $ok

new_repo
name=$(basename "$repo")
printf '{"adb_db_name":"%s"}\n' "$name" >"$repo/.local/test-adb.json"
for i in 1 2 3; do echo "$name file $i" >"$repo/f$i.txt"; done
git -C "$repo" add f1.txt f2.txt f3.txt
scan
ok=0; [[ $rc -eq 0 && $out == *"skipped adb_db_name"* ]] && ok=1
result "fixture value equal to the repository name is skipped" $ok

new_repo
printf '{"adb_display_name":"short"}\n' >"$repo/.local/test-adb.json"
echo "a short word" >"$repo/s.txt"
git -C "$repo" add s.txt
scan
ok=0; [[ $rc -eq 0 && $out == *"skipped adb_display_name"* ]] && ok=1
result "fixture value shorter than 8 characters is skipped" $ok

new_repo
echo "ocid1.tenancy.oc1..aaaa" >"$repo/ignored.txt"
scan
ok=0; [[ $rc -eq 0 ]] && ok=1
result "ignored file is not read" $ok

tracked_hit "upper-case OCID prefix fails" "OCID1.TENANCY.OC1..AAAA"
tracked_hit "mixed-case Oracle cloud host fails" "db.adb.example.OracleCloud.COM"

new_repo
printf '{"adb_db_name":%s}\n' '12345678' >"$repo/.local/test-adb.json"
scan
ok=0; [[ $rc -ne 0 && $out == *"adb_db_name"*"number"* ]] && ok=1
result "non-string fixture value fails naming the key" $ok

new_repo
printf 'module example.com/owner/modlastelement\n' >"$repo/go.mod"
printf '{"compartment_name":"modlastelement"}\n' >"$repo/.local/test-adb.json"
echo "modlastelement here" >"$repo/m.txt"
git -C "$repo" add go.mod m.txt
scan
ok=0; [[ $rc -eq 0 && $out == *"skipped compartment_name"* ]] && ok=1
result "fixture value equal to the module path's last element is skipped" $ok

new_repo
secret="Dbfixturename"
printf '{"adb_db_name":"%s"}\n' "$secret" >"$repo/.local/test-adb.json"
printf 'x\nalias %s_high = (...)\n' "$(tr "[:upper:]" "[:lower:]" <<<"$secret")" >"$repo/alias.txt"
git -C "$repo" add alias.txt
scan
ok=0; [[ $rc -ne 0 && $out == *"alias.txt:2:"*adb_db_name* ]] && ok=1
result "fixture value with a _suffix in another case fails" $ok

new_repo
printf 'x\n%s\n' "$(tr "[:lower:]" "[:upper:]" <<<"$secret")" >"$repo/upper.txt"
printf '{"adb_db_name":"%s"}\n' "$secret" >"$repo/.local/test-adb.json"
git -C "$repo" add upper.txt
scan
ok=0; [[ $rc -ne 0 && $out == *"upper.txt:2:"* ]] && ok=1
result "upper-case fixture value fails" $ok

new_repo
printf '{"adb_db_name":"%s"}\n' "$secret" >"$repo/.local/test-adb.json"
echo "clean" >"$repo/notes-$secret.txt"
scan
ok=0; [[ $rc -ne 0 && $out == *"file name of entry"*adb_db_name* ]] && ok=1
result "file name holding a fixture value fails" $ok
secret=""

new_repo
ln -s /Users/someone/thing "$repo/link"
git -C "$repo" add link
scan
ok=0; [[ $rc -ne 0 && $out == *"link"*"home directory"* ]] && ok=1
result "symlink target holding a home directory path fails" $ok

new_repo
printf 'ocid1.tenancy.oc1..aaaa\n' >"$repo/staged.txt"
git -C "$repo" add staged.txt
echo "clean now" >"$repo/staged.txt"
scan
ok=0; [[ $rc -ne 0 && $out == *"staged.txt (index):1:"* ]] && ok=1
result "staged blob differing from the working copy is scanned" $ok

if ((is_root)); then
	skip "unreadable file fails the scan naming it"
else
	new_repo
	echo "content" >"$repo/locked.txt"
	git -C "$repo" add locked.txt
	chmod 000 "$repo/locked.txt"
	scan
	chmod 600 "$repo/locked.txt"
	ok=0; [[ $rc -ne 0 && $out == *"could not read"*"locked.txt"* ]] && ok=1
	result "unreadable file fails the scan naming it" $ok
fi

secret="Leakyfixturevalue"
new_repo
printf '{"adb_db_name":"%s"}\n' "$secret" >"$repo/.local/test-adb.json"
printf 'x\n%s here\n' "$secret" >"$repo/notes-$secret.txt"
ln -s "/Users/someone/$secret" "$repo/link-$secret"
git -C "$repo" add "notes-$secret.txt" "link-$secret"
((is_root)) || chmod 000 "$repo/notes-$secret.txt"
scan
chmod 600 "$repo/notes-$secret.txt"
ok=0; [[ $rc -ne 0 && $out == *"entry "* ]] && ok=1
result "a sensitive file name is never printed in later messages" $ok

new_repo
printf '{"adb_db_name":"%s"}\n' "$secret" >"$repo/.local/test-adb.json"
printf 'x\n%s here\n' "$secret" >"$repo/hit-$secret.txt"
git -C "$repo" add "hit-$secret.txt"
bash_flags=(-x)
scan
bash_flags=()
ok=0; [[ $rc -ne 0 && $out == *"entry "* ]] && ok=1
result "under bash -x no fixture value or matched text is printed" $ok
secret=""

new_repo
printf 'ocid1.tenancy.oc1..aaaa\n' >"$repo/hidden.txt"
git -C "$repo" add hidden.txt
echo "clean now" >"$repo/hidden.txt"
git -C "$repo" update-index --assume-unchanged hidden.txt
scan
ok=0; [[ $rc -ne 0 && $out == *"hidden.txt (index):1:"* ]] && ok=1
result "an index blob git reports as unchanged is still scanned" $ok

# A failing line-number formatter must not hide a hit.
stubs=$tmp/stubs
mkdir -p "$stubs"
printf '#!/bin/sh\ncat >/dev/null\nexit 1\n' >"$stubs/cut"
chmod +x "$stubs/cut"
tracked_hit_path() {
	new_repo
	printf 'first line\nsee ocid1.tenancy.oc1..aaaa here\n' >"$repo/doc.md"
	git -C "$repo" add doc.md
	scan_path="$stubs:$PATH"
	scan
	scan_path=$PATH
}
tracked_hit_path
ok=0; [[ $rc -ne 0 ]] && ok=1
result "a failing formatter after a match fails the scan" $ok

# A formatter failure during the file-name check must not reveal the name.
secret="Namefixturevalue"
for mode in fail empty; do
	if [[ $mode == fail ]]; then
		printf '#!/bin/sh\ncat >/dev/null\nexit 1\n' >"$stubs/cut"
	else
		printf '#!/bin/sh\ncat >/dev/null\nexit 0\n' >"$stubs/cut"
	fi
	chmod +x "$stubs/cut"
	new_repo
	printf '{"adb_db_name":"%s"}\n' "$secret" >"$repo/.local/test-adb.json"
	printf 'x\nocid1.tenancy.oc1..aaaa %s\n' "$secret" >"$repo/doc-$secret.txt"
	git -C "$repo" add "doc-$secret.txt"
	scan_path="$stubs:$PATH"
	scan
	scan_path=$PATH
	ok=0; [[ $rc -ne 0 && $out == *"entry "* ]] && ok=1
	result "formatter failure ($mode) on a sensitive name never prints it" $ok
done
secret=""

echo "$run run, $passed passed, $failed failed, $skipped skipped"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
