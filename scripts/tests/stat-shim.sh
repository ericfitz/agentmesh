# shellcheck shell=bash
# Sourced by the script self-tests (not a test itself): mk_stat_shim builds a
# `stat` that behaves like GNU stat, BSD stat or neither, translating to the
# host's native syntax so the same test passes on macOS and Linux.
#
#   mk_stat_shim DIR gnu|bsd|junk
#
# Put DIR first on PATH. gnu accepts `-c FORMAT PATH...` and, like GNU stat,
# answers `-f` with a filesystem report that exits 0; bsd accepts
# `-f FORMAT PATH...` and refuses `-c`; junk prints junk and exits 0.
# The native stat is the first `stat` on the PATH in effect when the shim is
# made, found once then: the caller keeps the real stat first on PATH (not an
# earlier shim) while making each shim.

mk_stat_shim() {
	local dir=$1 flavor=$2 native native_kind
	case $flavor in gnu | bsd | junk) ;; *)
		echo "stat-shim: unknown flavor '$flavor'" >&2
		return 1
		;;
	esac
	native=$(command -v stat)
	if "$native" -c %a / >/dev/null 2>&1; then native_kind=gnu; else native_kind=bsd; fi
	mkdir -p "$dir"
	cat >"$dir/stat" <<ST
#!/usr/bin/env bash
native='$native'
native_kind='$native_kind'
flavor='$flavor'
# translate FORMAT: the native syntax for the format the shim was given.
tr_fmt() {
	if [[ \$flavor == gnu && \$native_kind == bsd ]]; then
		sed -e 's/%a/%Lp/g' <<<"\$1"
	elif [[ \$flavor == bsd && \$native_kind == gnu ]]; then
		sed -e 's/%Lp/%a/g' <<<"\$1"
	else
		printf '%s\n' "\$1"
	fi
}
case \$flavor:\${1:-} in
gnu:-c)
	f=\$(tr_fmt "\$2"); shift 2
	if [[ \$native_kind == gnu ]]; then exec "\$native" -c "\$f" "\$@"; else exec "\$native" -f "\$f" "\$@"; fi ;;
gnu:-f)
	printf '  File: "%s"\n    ID: 0 Namelen: 255 Type: ext2/ext3\nBlock size: 4096\n' "\${*: -1}"; exit 0 ;;
bsd:-c)
	echo "stat: illegal option -- c" >&2; exit 1 ;;
bsd:-f)
	f=\$(tr_fmt "\$2"); shift 2
	if [[ \$native_kind == gnu ]]; then exec "\$native" -c "\$f" "\$@"; else exec "\$native" -f "\$f" "\$@"; fi ;;
junk:*)
	echo junk; exit 0 ;;
esac
exec "\$native" "\$@"
ST
	chmod +x "$dir/stat"
}
