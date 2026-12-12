# shellcheck shell=bash
# Sourced helper (no shebang, not run directly): file mode and owner, one
# probe for every script. GNU stat is tried first (stat -c), BSD stat second
# (stat -f); each result is captured on its own and validated, because GNU
# `stat -f` selects filesystem status (it prints a report, not a mode, and may
# exit 0), so an exit status alone proves nothing. Neither probe follows a
# symlink: the answer is about PATH itself.
#
#   file_mode PATH         prints the 3 or 4 octal digits of the mode
#   file_mode_owner PATH   prints "MODE UID"
#
# Either returns nonzero (and prints a message naming PATH on standard error)
# when neither probe yields a valid result. Callers fail closed explicitly:
#   m=$(file_mode "$d") || die "..."
# It sets no shell option and leaves no variable behind.

file_mode() {
	local p=${1-} out
	[[ -n $p ]] || {
		echo "filestat: file_mode needs a path" >&2
		return 2
	}
	if out=$(stat -c %a -- "$p" 2>/dev/null) && [[ $out =~ ^[0-7]{3,4}$ ]]; then
		printf '%s\n' "$out"
		return 0
	fi
	if out=$(stat -f %Lp -- "$p" 2>/dev/null) && [[ $out =~ ^[0-7]{3,4}$ ]]; then
		printf '%s\n' "$out"
		return 0
	fi
	echo "filestat: cannot read the mode of $p" >&2
	return 1
}

file_mode_owner() {
	local p=${1-} out
	[[ -n $p ]] || {
		echo "filestat: file_mode_owner needs a path" >&2
		return 2
	}
	if out=$(stat -c '%a %u' -- "$p" 2>/dev/null) && [[ $out =~ ^[0-7]{3,4}\ [0-9]+$ ]]; then
		printf '%s\n' "$out"
		return 0
	fi
	if out=$(stat -f '%Lp %u' -- "$p" 2>/dev/null) && [[ $out =~ ^[0-7]{3,4}\ [0-9]+$ ]]; then
		printf '%s\n' "$out"
		return 0
	fi
	echo "filestat: cannot read the mode and owner of $p" >&2
	return 1
}
