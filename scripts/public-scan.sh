#!/usr/bin/env bash
# Fails when a file or commit message headed for the public repository holds deployment details:
# an OCID, an Oracle cloud host name, an OCI region identifier, a home
# directory path, or a value of .local/test-adb.json. It reads every file
# name, every stage-zero index blob (git ls-files -s), the working copy of
# every tracked and every untracked, unignored path (the target text of a
# symlink), refuses unmerged entries, and reads the message of every commit
# since the merge base with CHECK_BASE (default origin/main). It prints the item and line of each
# hit, never the text. A path whose name is itself a hit is named only by its
# entry number from then on. Entries are numbered from 1 in the order of
# `git ls-files -s` (one per index entry), then continue through
# `git ls-files --others --exclude-standard`; run those two commands in the
# repository root to map entry N back to its path locally. Any read, match or enumeration failure fails the
# scan. This script holds the patterns and is the only
# exempt path; a false positive is fixed by rewording the file.
set -euo pipefail
# Never trace: fixture values, file names and matched text pass through here.
set +xv
# Bytes, not characters: in a UTF-8 locale grep misses a hit on a line that
# holds an invalid byte.
export LC_ALL=C

die() {
	echo "public-scan: $*" >&2
	exit 1
}

command -v git >/dev/null 2>&1 || die "git not found on PATH"
root=$(git rev-parse --show-toplevel 2>/dev/null) || die "not inside a git repository"
cd "$root"
# The merge base with CHECK_BASE (check-base.sh, the gate's rule): the messages
# of the commits since it are scanned too.
base_out=$("$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-base.sh" "${CHECK_BASE:-origin/main}") || die "${base_out#ERR }"
merge_base=${base_out#OK }

exempt=("scripts/public-scan.sh")

# Pattern flags: "i" matches case-insensitively.
patterns=(
	'ocid1\.'
	'oraclecloud\.com'
	'(^|[^A-Za-z0-9_-])[a-z]{2}-[a-z]+-[0-9]+($|[^A-Za-z0-9_-])'
	'/Users/[A-Za-z0-9_.-]+'
	'/home/[A-Za-z0-9_.-]+'
)
pflags=(i i "" "" "")
labels=("OCID" "Oracle cloud host" "OCI region identifier" "macOS home directory path" "Linux home directory path")

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

value_keys=()
repo_name=$(basename "$root")
module_last=""
if [[ -f go.mod ]]; then
	module_last=$(awk '$1 == "module" { n = split($2, p, "/"); print p[n]; exit }' go.mod)
fi
# add_value FILE FILTER LABEL: the string at the jq FILTER of FILE (null: not
# compared) becomes a pattern named LABEL.
add_value() {
	local file=$1 filter=$2 key=$3 kind raw i
	kind=$(jq -r "($filter) | type" "$file") || die "could not read $key from $file"
	case $kind in
	null)
		echo "public-scan: $file has no $key; not compared"
		return 0
		;;
	string) ;;
	*) die "$file key $key is a $kind, want a string" ;;
	esac
	raw=$tmp/raw-$key
	jq -j "$filter" "$file" >"$raw" || die "could not read $key from $file"
	(($(wc -l <"$raw") == 0)) || die "$file key $key holds a line break"
	if (($(wc -c <"$raw") < 8)); then
		echo "public-scan: skipped $key (shorter than 8 characters)"
	elif printf '%s' "$repo_name" | cmp -s - "$raw" || printf '%s' "$module_last" | cmp -s - "$raw"; then
		echo "public-scan: skipped $key (equal to the project's own name)"
	else
		i=${#value_keys[@]}
		{
			printf '(^|[^A-Za-z0-9])'
			sed 's/[][\.*^$+?(){}|/]/\\&/g' "$raw" | tr -d '\n'
			printf '($|[^A-Za-z0-9])\n'
		} >"$tmp/value$i" || die "could not prepare the pattern for $key"
		value_keys+=("$key")
	fi
}
# Fixture values from .local/test-adb.json, and the database's identity value
# from the copy .local/test-db.json. Each value stays in a file: it is never
# held in a shell variable or passed as an argument. Each becomes a
# case-insensitive regex bounded by anything that is not a letter or digit (so
# "_" is a boundary), read by grep with -f.
for fixture in .local/test-adb.json .local/test-db.json; do
	[[ -f $fixture ]] || continue
	command -v jq >/dev/null 2>&1 || die "jq not found on PATH (needed to read $fixture)"
	jq -e 'type == "object"' "$fixture" >/dev/null 2>&1 || die "$fixture is not a JSON object"
	if [[ $fixture == .local/test-adb.json ]]; then
		for key in oci_region compartment_name adb_display_name adb_db_name; do
			add_value "$fixture" ".[\"$key\"]" "$key"
		done
	else
		add_value "$fixture" '.oracle.identity_value? // null' identity_value
	fi
done

hits=0
errors=0
items=0

# The arguments of match's first pass: every pattern and every value file.
any=()
for i in "${!patterns[@]}"; do any+=(-e "${patterns[i]}"); done
for i in "${!value_keys[@]}"; do any+=(-f "$tmp/value$i"); done

# run_grep FILE ARGS...: line numbers of matches go to $tmp/lines; the
# matched text never enters a shell variable. Returns grep's status (0 is a
# hit whatever happens to the formatting), or 2 when a later stage of the
# pipeline fails, so a hit is never lost and the scan fails.
run_grep() {
	local file=$1 rc
	local -a st
	shift
	set +e
	grep "$@" -- "$file" 2>/dev/null | cut -d: -f1 >"$tmp/lines"
	st=("${PIPESTATUS[@]}")
	set -e
	rc=${st[0]}
	if ((rc <= 1 && st[1] != 0)); then
		return 2
	fi
	if ((rc == 0)) && [[ ! -s $tmp/lines ]]; then
		return 2
	fi
	return "$rc"
}

# report WHERE LABEL: one line per hit line number in $tmp/lines.
report() {
	local line
	while IFS= read -r line; do
		echo "public-scan: $1:$line: $2"
		hits=$((hits + 1))
	done <"$tmp/lines"
}

# match FILE WHERE: every pattern and value over FILE; hits reported as WHERE:line.
match() {
	local file=$1 where=$2 i rc=0
	# One pass first, with every pattern and value, all case-insensitive: it
	# matches whenever a pass below would, so a file it clears has no hit.
	# The passes below then run only on a file with one, to name it.
	grep -aqEi "${any[@]}" -- "$file" 2>/dev/null || rc=$?
	case $rc in
	0) ;;
	1) return 0 ;;
	*)
		echo "public-scan: could not read or match $where" >&2
		errors=$((errors + 1))
		return 0
		;;
	esac
	for i in "${!patterns[@]}"; do
		rc=0
		if [[ ${pflags[i]} == i ]]; then
			run_grep "$file" -anEi -e "${patterns[i]}" || rc=$?
		else
			run_grep "$file" -anE -e "${patterns[i]}" || rc=$?
		fi
		case $rc in
		0) report "$where" "${labels[i]}" ;;
		1) ;;
		*)
			echo "public-scan: could not read or match $where" >&2
			errors=$((errors + 1))
			return 0
			;;
		esac
	done
	for i in "${!value_keys[@]}"; do
		rc=0
		run_grep "$file" -anEi -f "$tmp/value$i" || rc=$?
		case $rc in
		0) report "$where" "value of ${value_keys[i]} from $fixture" ;;
		1) ;;
		*)
			echo "public-scan: could not read or match $where" >&2
			errors=$((errors + 1))
			return 0
			;;
		esac
	done
}

is_exempt() {
	local e
	for e in "${exempt[@]}"; do
		[[ $1 == "$e" ]] && return 0
	done
	return 1
}

# label_for PATH N: checks the file name and sets $label: the path, or, when the
# name is a hit or could not be checked, "entry N" so the name is never printed.
label_for() {
	local before_hits=$hits before_errors=$errors
	printf '%s\n' "$1" >"$tmp/name"
	match "$tmp/name" "file name of entry $2"
	# The path is printed only when the name check found nothing and failed nothing.
	if ((hits == before_hits && errors == before_errors)); then label=$1; else label="entry $2"; fi
}

# scan_worktree PATH LABEL: the working copy of PATH (a link's target text).
scan_worktree() {
	local f=$1 where=$2
	if [[ -L $f ]]; then
		if ! readlink -- "$f" >"$tmp/link" 2>/dev/null; then
			echo "public-scan: could not read link $where" >&2
			errors=$((errors + 1))
			return 0
		fi
		match "$tmp/link" "$where (link target)"
	elif [[ -f $f ]]; then
		match "$f" "$where"
	elif [[ -e $f ]]; then
		echo "public-scan: $where is not a regular file or a link" >&2
		errors=$((errors + 1))
	fi
}

# Tracked paths: name, stage-zero index blob, working copy.
git ls-files -s -z >"$tmp/stage" || die "git ls-files -s failed"
n=0
while IFS= read -r -d '' entry; do
	n=$((n + 1))
	meta=${entry%%$'\t'*}
	f=${entry#*$'\t'}
	is_exempt "$f" && continue
	read -r mode sha stage <<<"$meta"
	label_for "$f" "$n"
	if [[ $stage != 0 ]]; then
		echo "public-scan: $label is unmerged (stage $stage); resolve it before scanning" >&2
		errors=$((errors + 1))
		continue
	fi
	items=$((items + 1))
	if [[ $mode != 160000 ]]; then
		if git cat-file blob "$sha" >"$tmp/blob" 2>/dev/null; then
			match "$tmp/blob" "$label (index)"
		else
			echo "public-scan: could not read the index blob of $label" >&2
			errors=$((errors + 1))
		fi
	fi
	scan_worktree "$f" "$label"
done <"$tmp/stage"

# Untracked, unignored paths: name and working copy.
git ls-files -z --others --exclude-standard >"$tmp/untracked" || die "git ls-files --others failed"
while IFS= read -r -d '' f; do
	n=$((n + 1))
	is_exempt "$f" && continue
	label_for "$f" "$n"
	items=$((items + 1))
	scan_worktree "$f" "$label"
done <"$tmp/untracked"

# Commit messages since the merge base.
git rev-list "$merge_base..HEAD" >"$tmp/commits" || die "git rev-list failed"
commits=0
while IFS= read -r sha; do
	commits=$((commits + 1))
	if git log -1 --format=%B "$sha" >"$tmp/msg" 2>/dev/null; then
		match "$tmp/msg" "commit $sha message"
	else
		echo "public-scan: could not read the message of commit $sha" >&2
		errors=$((errors + 1))
	fi
done <"$tmp/commits"

if ((errors > 0)); then
	echo "public-scan: scan incomplete ($errors error(s))" >&2
	exit 1
fi
if ((hits > 0)); then
	echo "public-scan: $hits hit(s) in $items path(s) and $commits commit message(s) scanned" >&2
	exit 1
fi
echo "public-scan: $items path(s) and $commits commit message(s) clean"
