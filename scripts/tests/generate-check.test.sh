#!/usr/bin/env bash
# Self-test for `make generate-check` in a temporary git copy of the repository:
# committed generated output that is stale against the spec fails the check, and
# regenerated, committed output passes it. Prints one line per case and a count.
set -euo pipefail
# make hands a command-line CHECK_BASE (make check CHECK_BASE=origin/part-2) to
# this test, both in the environment and in MAKEFLAGS, which the make runs below
# would read again; the cases below expect the Makefile's own default, so drop all.
unset CHECK_BASE MAKEFLAGS MFLAGS MAKEOVERRIDES MAKELEVEL

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
for f in Makefile go.mod tools.mod api/openapi.yaml internal/api/api.gen.go; do
	[[ -f $root/$f ]] || { echo "generate-check.test: $root/$f not found" >&2; exit 1; }
done
command -v rsync >/dev/null 2>&1 || { echo "generate-check.test: rsync not found on PATH" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
copy=$tmp/repo

rsync -a --exclude .git --exclude .claude --exclude .superpowers --exclude .local --exclude bin "$root/" "$copy/"
gitc() { git -C "$copy" -c user.name=selftest -c user.email=selftest@example.invalid "$@"; }
gitc init -q
gitc add -A
gitc commit -qm base

run=0 passed=0 failed=0 failed_names=()
result() {
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1)); echo "PASS $1"
	else
		failed=$((failed + 1)); failed_names+=("$1"); echo "FAIL $1"
	fi
}
gencheck() {
	set +e
	make -C "$copy" generate-check >/dev/null 2>&1
	rc=$?
	set -e
}

cp "$copy/internal/api/api.gen.go" "$tmp/fresh"
echo >>"$copy/internal/api/api.gen.go"
gencheck
ok=0; ((rc != 0)) && ok=1; result "uncommitted stale output fails" $ok
ok=0; cmp -s "$copy/internal/api/api.gen.go" "$tmp/fresh" || ok=1; result "the check leaves the working file as it was" $ok

cp "$tmp/fresh" "$copy/internal/api/api.gen.go"
printf 'x-selftest: true\n' >>"$copy/api/openapi.yaml"
make -C "$copy" generate >/dev/null 2>&1
gencheck
ok=0; ((rc == 0)) && ok=1
cmp -s "$copy/internal/api/api.gen.go" "$tmp/fresh" && ok=0
result "up-to-date uncommitted tree passes" $ok
gitc checkout -q -- api/openapi.yaml internal/api/api.gen.go

echo >>"$copy/internal/api/api.gen.go"
gitc commit -qam stale
gencheck
ok=0; ((rc != 0)) && ok=1; result "committed stale output fails" $ok

cp "$tmp/fresh" "$copy/internal/api/api.gen.go"
gitc commit -qam regenerated
gencheck
ok=0; ((rc == 0)) && ok=1; result "regenerated, committed output passes" $ok

# The copy has no origin remote, so CHANGED cannot be computed.
set +e
out=$(make -C "$copy" selected-print 2>&1)
rc=$?
set -e
ok=0; [[ $rc -ne 0 && $out == *"origin/main"* ]] && ok=1; result "selection without origin/main fails naming it" $ok
set +e
out=$(make -C "$copy" selected-print CHANGED=scripts/x.sh 2>&1)
rc=$?
set -e
ok=0; [[ $rc -eq 0 && $out == "scripts-test" ]] && ok=1; result "selection with CHANGED given works without origin/main" $ok

# A failing git inside the CHANGED computation fails the run loudly.
gitc update-ref refs/remotes/origin/main HEAD
stubs=$tmp/stubs
mkdir -p "$stubs"
real_git=$(command -v git)
# shellcheck disable=SC2016 # the stub's own $1 and $@, expanded when it runs
printf '#!/bin/sh\ncase "$1" in ls-files) echo "stub: ls-files fails" >&2; exit 1;; esac\nexec "%s" "$@"\n' "$real_git" >"$stubs/git"
chmod +x "$stubs/git"
set +e
out=$(PATH="$stubs:$PATH" make -C "$copy" selected-print 2>&1)
rc=$?
set -e
ok=0; [[ $rc -ne 0 && $out == *"git diff or git ls-files failed"* ]] && ok=1; result "a failing git ls-files in CHANGED fails loudly" $ok

# The operationId table is covered by generate-check.
cp "$copy/internal/api/operation_ids.gen.go" "$tmp/ids"
echo "// stale" >>"$copy/internal/api/operation_ids.gen.go"
gencheck
ok=0; ((rc != 0)) && ok=1; result "stale operation_ids.gen.go fails" $ok
cp "$tmp/ids" "$copy/internal/api/operation_ids.gen.go"

# A failing generator leaves the generated files as they were and fails naming it.
gostubs=$tmp/gostubs
mkdir -p "$gostubs"
# shellcheck disable=SC2016 # the stub's own $1 and $@, expanded when it runs
printf '#!/bin/sh\ncase "$1" in generate) echo broken >>"%s"; echo "stub: generate fails" >&2; exit 1;; esac\nexec "%s" "$@"\n' "$copy/internal/api/api.gen.go" "$(command -v go)" >"$gostubs/go"
chmod +x "$gostubs/go"
cp "$copy/internal/api/api.gen.go" "$tmp/before"
set +e
out=$(PATH="$gostubs:$PATH" make -C "$copy" generate-check 2>&1)
rc=$?
set -e
ok=0; [[ $rc -ne 0 && $out == *"go generate failed"* ]] && cmp -s "$copy/internal/api/api.gen.go" "$tmp/before" && ok=1
result "a failing generator fails and leaves the files as they were" $ok

# Close the reader before the generator fails. A broken diagnostic pipe
# must not bypass cleanup or stop it between the two files.
cat >"$gostubs/go" <<'EOF'
#!/bin/sh
set -eu
echo regenerated >internal/api/api.gen.go
echo regenerated >internal/api/operation_ids.gen.go
exit 1
EOF
set +e
PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1 | :
rc=${PIPESTATUS[0]}
set -e
ok=0
if ((rc == 1)) && cmp -s "$tmp/before" "$copy/internal/api/api.gen.go" &&
	cmp -s "$tmp/ids" "$copy/internal/api/operation_ids.gen.go"; then
	ok=1
fi
result "closed diagnostic pipe cannot prevent restoration" $ok

# Re-enter while the first check owns the marker. Guard against recursion
# if a broken check lets the nested invocation reach the generator.
cat >"$gostubs/go" <<'EOF'
#!/bin/sh
set -eu
[ -z "${NESTED:-}" ] || exit 0
NESTED=1 bash scripts/generate-check.sh && exit 1
test -d .local/generate-check/pending
EOF
rc=0
out=$(PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1) || rc=$?
ok=0
if ((rc == 0)) && [[ $out == *"active run"* && ! -e $copy/.local/generate-check/pending ]]; then ok=1; fi
result "overlap is refused without removing the first check's marker" $ok

# Simulate a terminal closing while a generator still has writes pending.
# For INT and TERM, signal both the check and the generator.
cat >"$gostubs/go" <<'EOF'
#!/bin/sh
set -eu
if [ "$SIGNAL" = HUP ]; then
	kill -HUP "$PPID"
	sleep 1
fi
echo regenerated >internal/api/api.gen.go
echo regenerated >internal/api/operation_ids.gen.go
if [ "$SIGNAL" = HUP ]; then echo finished; exit 0; fi
kill -s "$SIGNAL" "$PPID"
kill -s "$SIGNAL" "$$"
EOF
for signal in INT TERM HUP; do
	echo "// local edit to API" >"$copy/internal/api/api.gen.go"
	echo "// local edit to IDs" >"$copy/internal/api/operation_ids.gen.go"
	cp "$copy/internal/api/api.gen.go" "$tmp/before-api"
	cp "$copy/internal/api/operation_ids.gen.go" "$tmp/before-ids"
	expected=130
	if [[ $signal == TERM ]]; then expected=143; fi
	if [[ $signal == HUP ]]; then expected=129; fi
	rc=0
	# Capture the inherited output pipe so even an orphaned generator
	# finishes its writes before we compare the working files.
	out=$(SIGNAL=$signal PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1) || rc=$?
	ok=0
	if ((rc == expected)) && [[ $signal != HUP || $out == *finished* ]] &&
		cmp -s "$tmp/before-api" "$copy/internal/api/api.gen.go" &&
		cmp -s "$tmp/before-ids" "$copy/internal/api/operation_ids.gen.go"; then
		ok=1
	fi
	result "$signal stops the check and restores both uncommitted files" $ok
done

# The old backups predate these edits. An interrupted first backup must
# leave the working files alone and must not advertise the old copies.
saved=$copy/.local/generate-check
echo "// newer API" >>"$copy/internal/api/api.gen.go"
echo "// newer IDs" >>"$copy/internal/api/operation_ids.gen.go"
cp "$copy/internal/api/api.gen.go" "$tmp/before-api"
cp "$copy/internal/api/operation_ids.gen.go" "$tmp/before-ids"
cat >"$gostubs/cp" <<'EOF'
#!/bin/sh
kill -TERM "$PPID"
exit 0
EOF
chmod +x "$gostubs/cp"
rc=0
out=$(PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1) || rc=$?
ok=0
if ((rc == 143)) && [[ ! -e $saved/pending ]] &&
	cmp -s "$tmp/before-api" "$copy/internal/api/api.gen.go" &&
	cmp -s "$tmp/before-ids" "$copy/internal/api/operation_ids.gen.go"; then
	ok=1
fi
result "TERM during first backup leaves no stale recovery marker" $ok
if [[ -d $saved/pending ]]; then rmdir "$saved/pending"; fi

# Kill only the check process, either during generation or between the
# two restores. A second check must refuse to overwrite either backup.
cat >"$gostubs/cp" <<'EOF'
#!/bin/sh
case $1 in
	*/.local/generate-check/operation_ids.gen.go)
		if [ "$SIGNAL" = TERM ]; then kill -KILL "$PPID"; exit 1; fi ;;
esac
exec "$REAL_CP" "$@"
EOF
for signal in KILL TERM; do
	rc=0
	out=$(REAL_CP=$(command -v cp) SIGNAL=$signal PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1) || rc=$?
	retry=0
	out=$(SIGNAL=TERM PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1) || retry=$?
	ok=0
	if ((rc == 137 && retry == 1)) && [[ -d $saved/pending && $out == *recover* ]] &&
		cmp -s "$tmp/before-api" "$saved/api.gen.go" &&
		cmp -s "$tmp/before-ids" "$saved/operation_ids.gen.go"; then
		ok=1
	fi
	result "retry preserves backups after SIGKILL in $signal case" $ok
	cp "$tmp/before-api" "$copy/internal/api/api.gen.go"
	cp "$tmp/before-ids" "$copy/internal/api/operation_ids.gen.go"
	if [[ -d $saved/pending ]]; then rmdir "$saved/pending"; fi
done

# Simulate a write failure for the first restore only. The other file
# must still be recovered, and the error must identify the saved copy.
cat >"$gostubs/cp" <<'EOF'
#!/bin/sh
case $1 in */.local/generate-check/api.gen.go) exit 1 ;; esac
exec "$REAL_CP" "$@"
EOF
chmod +x "$gostubs/cp"
cp "$tmp/before-api" "$copy/internal/api/api.gen.go"
cp "$tmp/before-ids" "$copy/internal/api/operation_ids.gen.go"
rc=0
out=$(REAL_CP=$(command -v cp) SIGNAL=TERM PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1) || rc=$?
ok=0
if [[ $rc != 0 && $out == *"internal/api/api.gen.go"* && $out == *".local/generate-check/api.gen.go"* ]] &&
	cmp -s "$tmp/before-api" "$copy/.local/generate-check/api.gen.go" &&
	cmp -s "$tmp/before-ids" "$copy/internal/api/operation_ids.gen.go"; then
	ok=1
fi
result "one restore failure names its backup and the other file is restored" $ok

# A retry must not replace the only good copy with the generated bytes.
rc=0
out=$(SIGNAL=TERM PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1) || rc=$?
ok=0
if [[ $rc == 1 && $out == *"recover"* && $out == *"$saved"* ]] &&
	cmp -s "$tmp/before-api" "$saved/api.gen.go"; then
	ok=1
fi
result "retry after failed restore preserves backups and explains recovery" $ok

cp "$tmp/before-api" "$copy/internal/api/api.gen.go"
if [[ -d $saved/pending ]]; then rmdir "$saved/pending"; fi
set +e
REAL_CP=$(command -v cp) SIGNAL=TERM PATH="$gostubs:$PATH" bash "$copy/scripts/generate-check.sh" 2>&1 | :
rc=${PIPESTATUS[0]}
set -e
ok=0
if ((rc == 1)) && cmp -s "$tmp/before-api" "$saved/api.gen.go" &&
	cmp -s "$tmp/before-ids" "$copy/internal/api/operation_ids.gen.go"; then
	ok=1
fi
result "closed diagnostic pipe during first restore failure still recovers second file" $ok

# No go on the PATH fails naming it (a PATH of the essentials only).
nogo=$tmp/nogo
mkdir -p "$nogo"
for t in bash env dirname basename cp mkdir cmp; do ln -s "$(command -v "$t")" "$nogo/$t"; done
set +e
out=$(PATH="$nogo" "$nogo/bash" "$copy/scripts/generate-check.sh" 2>&1)
rc=$?
set -e
ok=0; [[ $rc -ne 0 && $out == *"go not found on PATH"* ]] && ok=1
result "no go on the PATH fails naming it" $ok

set +e
out=$(bash "$copy/scripts/generate-check.sh" extra 2>&1)
rc=$?
set -e
ok=0; [[ $rc -ne 0 && $out == *"takes no argument"* ]] && ok=1
result "an argument is refused" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
