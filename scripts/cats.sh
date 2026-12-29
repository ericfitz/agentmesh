#!/usr/bin/env bash
# Runs CATS OpenAPI fuzzing against a local loopback agentmesh server, writes
# the full report and console log under .local/test-out/cats/run.XXXXXX/, and
# prints only a concise summary (run/passed/warnings/errors and failing test
# names, never response bodies or credentials).
#
#   scripts/cats.sh --server http://127.0.0.1:8420 [options]
#
# Options:
#   --server URL           Loopback literal HTTP server base URL (required;
#                          http://127.0.0.1:<port> or http://[::1]:<port>)
#   --operations OP1,OP2   Comma-separated OpenAPI operationIds (default:
#                          getLiveness, unless --skip-operations is given)
#   --skip-operations OPS  Comma-separated operationIds to leave out (runs every
#                          other operation; mutually exclusive with --operations)
#   --fuzzers NAMES        Comma-separated CATS fuzzer names (default: all of
#                          the full profile's), for example HappyPath
#   --token-file PATH      Mode 0600 file holding a single throwaway test bearer
#                          token line; passed via a temporary 0600 headers file
#                          removed before killing cats on exit/signal, never on
#                          argv
#   --basic-file PATH      Mode 0600 file holding one throwaway client_id:secret
#                          line; sent as HTTP Basic on /oauth/token, which
#                          authenticates a client by Basic or an assertion and
#                          takes no bearer (identity-21). The token file's
#                          bearer goes to /v1/* only.
#   --ref-data PATH        CATS --refData YAML file
#   --contract PATH        OpenAPI contract YAML file (default: api/openapi.yaml)
#   --ignore-response-regex REGEX
#                          CATS --ignoreResponseRegex scoped to this invocation
#
# The summary line is "cats: N run, P passed, F failed, W warnings (report: DIR)";
# a run fails (exit 1) when F > 0, when CATS ran no tests, or when its report
# shows I/O errors or a run status other than COMPLETED.
#
# State: each run writes to a fresh mktemp directory under .local/test-out/cats/
# (mode 700; old run directories stay for inspection; every file in the report
# is made mode 600 after the run, whatever umask CATS wrote it under; the full
# report holds request headers, so it is never written under a tracked path) and runs cats with cwd set
# to that run directory so replay.env.example never touches the repo root.
# Temporary .hdr.* directories holding any bearer token are deleted first in
# cleanup (EXIT, HUP, INT, QUIT, TERM), and stale .hdr.* directories whose owner
# PID is dead are swept at startup.
set -euo pipefail
set +xv
set +a
umask 077

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=scripts/lib/filestat.sh
. "$repo/scripts/lib/filestat.sh"

die() {
	echo "cats: $*" >&2
	exit 1
}

usage_err() {
	echo "cats: $*" >&2
	usage >&2
	exit 2
}

usage() {
	cat <<'EOF'
usage: scripts/cats.sh --server http://127.0.0.1:<port> [options]
  --server URL          loopback literal HTTP base URL: http://127.0.0.1:<port> or http://[::1]:<port>
  --operations OP,...   comma-separated OpenAPI operationIds (default: getLiveness)
  --skip-operations OP,...  operationIds to leave out; runs every other operation (mutually exclusive with --operations)
  --fuzzers NAME,...    comma-separated CATS fuzzer names (default: the full profile's)
  --token-file PATH     mode 0600 file holding one throwaway test token only (/livez does not authenticate the listener)
  --basic-file PATH     mode 0600 file holding one throwaway client_id:secret line, sent as HTTP Basic on /oauth/token
  --ref-data PATH       CATS --refData YAML file
  --contract PATH       OpenAPI contract YAML file (default: api/openapi.yaml)
  --ignore-response-regex REGEX  CATS --ignoreResponseRegex scoped to this invocation
EOF
}

server="" operations="" skip_operations="" fuzzers="" token_file="" basic_file="" ref_data="" contract_arg="" ignore_regex=""

while (($# > 0)); do
	arg=$1
	shift
	if [[ $arg == -h || $arg == --help ]]; then
		usage
		exit 0
	fi
	(($# > 0)) && [[ -n $1 ]] || usage_err "$arg requires a value"
	val=$1
	shift
	case $arg in
	--server) server=$val ;;
	--operations) operations=$val ;;
	--skip-operations) skip_operations=$val ;;
	--fuzzers) fuzzers=$val ;;
	--token-file) token_file=$val ;;
	--basic-file) basic_file=$val ;;
	--ref-data) ref_data=$val ;;
	--contract) contract_arg=$val ;;
	--ignore-response-regex) ignore_regex=$val ;;
	*) usage_err "unknown argument '$arg'" ;;
	esac
done

[[ -n $server ]] || usage_err "--server is required (loopback literal HTTP URL, e.g. http://127.0.0.1:8420)"
if [[ ! $server =~ ^http://(127\.0\.0\.1|\[::1\]):([0-9]{1,5})$ ]]; then
	usage_err "--server must be a loopback literal HTTP base URL (http://127.0.0.1:<port> or http://[::1]:<port>)"
fi
port=${BASH_REMATCH[2]}
if ((10#$port < 1 || 10#$port > 65535)); then
	usage_err "--server port must be from 1 to 65535"
fi

if [[ -n $skip_operations && -n $operations ]]; then
	usage_err "--skip-operations and --operations are mutually exclusive"
fi
if [[ -z $operations && -z $skip_operations ]]; then
	operations="getLiveness"
fi

# check_list LABEL VALUE PATTERN: a comma-separated list of names of one form.
check_list() {
	local label=$1 value=$2 pattern=$3
	if [[ $value == *$'\n'* || $value == *$'\r'* ]]; then
		usage_err "$label must not contain newlines"
	fi
	if [[ $value == ,* || $value == *, || $value == *,,* ]]; then
		usage_err "$label must not contain empty entries"
	fi
	if [[ ! $value =~ ^$pattern(,$pattern)*$ ]]; then
		usage_err "invalid name in $label"
	fi
}
if [[ -n $operations ]]; then
	check_list --operations "$operations" '[a-zA-Z][a-zA-Z0-9_]{0,63}'
fi
if [[ -n $skip_operations ]]; then
	check_list --skip-operations "$skip_operations" '[a-zA-Z][a-zA-Z0-9_]{0,63}'
fi
if [[ -n $fuzzers ]]; then
	check_list --fuzzers "$fuzzers" '[A-Za-z][A-Za-z0-9]{0,63}'
fi
if [[ -n $ignore_regex && ($ignore_regex == *$'\n'* || $ignore_regex == *$'\r'*) ]]; then
	usage_err "--ignore-response-regex must not contain newlines"
fi

# check_dir PATH: real directory owned by this user, not group- or other-writable.
check_dir() {
	local d=$1 mode
	[[ ! -L $d ]] || die "$d is a symlink; refusing to use it"
	[[ -d $d ]] || die "$d is not a directory"
	[[ -O $d ]] || die "$d is not owned by you"
	mode=$(file_mode "$d") || die "cannot read the mode of $d"
	if ((8#$mode & 8#022)); then
		die "$d is group- or other-writable (mode $mode); refusing to use it"
	fi
}

ensure_dir() {
	local d=$1
	if [[ -L $d ]]; then die "$d is a symlink; refusing to write through it"; fi
	if [[ -e $d && ! -d $d ]]; then die "$d exists and is not a directory"; fi
	if [[ ! -e $d ]]; then mkdir -m 700 "$d" || die "cannot create $d"; fi
	check_dir "$d"
}

check_regular_owned() {
	local label=$1 f=$2
	[[ ! -L $f ]] || die "$label $f must not be a symlink"
	[[ -f $f ]] || die "$label $f does not exist or is not a regular file"
	[[ -O $f ]] || die "$label $f is not owned by you"
}

if [[ -n $ref_data ]]; then
	check_regular_owned "--ref-data" "$ref_data"
	ref_dir=$(cd "$(dirname "$ref_data")" && pwd) || die "cannot resolve --ref-data directory"
	ref_data=$ref_dir/$(basename "$ref_data")
fi
if [[ -n $contract_arg ]]; then
	check_dir "$(dirname -- "$contract_arg")"
	check_regular_owned "--contract" "$contract_arg"
	c_dir=$(cd -- "$(dirname -- "$contract_arg")" && pwd) || die "cannot resolve --contract directory"
	contract_arg=$c_dir/$(basename -- "$contract_arg")
fi

tmp_hdr=""
cats_pid=""
cleanup() {
	trap '' HUP INT QUIT TERM
	# Delete the temporary headers directory FIRST so the bearer token never
	# remains on disk even if cats ignores TERM or takes time to exit.
	if [[ -n $tmp_hdr && -d $tmp_hdr && ! -L $tmp_hdr ]]; then
		rm -rf "$tmp_hdr"
		tmp_hdr=""
	fi
	if [[ -n $cats_pid ]]; then
		kill -TERM "$cats_pid" 2>/dev/null || true
		local i=0
		while ((i < 20)) && kill -0 "$cats_pid" 2>/dev/null; do
			sleep 0.1
			i=$((i + 1))
		done
		if kill -0 "$cats_pid" 2>/dev/null; then
			kill -KILL "$cats_pid" 2>/dev/null || true
		fi
		wait "$cats_pid" 2>/dev/null || true
		cats_pid=""
	fi
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 131' QUIT
trap 'exit 143' TERM

# sweep_stale_headers DIR: removes leftover .hdr.* and .hdr-stage.* directories
# from crashed or SIGKILL'd runs. A .hdr-stage.* without a pid file is swept
# only when older than 60 seconds so a concurrent live run's staging window is
# never touched.
sweep_stale_headers() {
	local dir=$1 d old_pid
	for d in "$dir"/.hdr.*; do
		[[ -e $d ]] || continue
		[[ -d $d && ! -L $d && -O $d ]] || continue
		old_pid=""
		if [[ -f $d/pid && ! -L $d/pid ]]; then
			IFS= read -r old_pid <"$d/pid" || true
		fi
		if [[ ! $old_pid =~ ^[1-9][0-9]*$ ]] || ! kill -0 "$old_pid" 2>/dev/null; then
			rm -rf "$d"
		fi
	done
	for d in "$dir"/.hdr-stage.*; do
		[[ -e $d ]] || continue
		[[ -d $d && ! -L $d && -O $d ]] || continue
		old_pid=""
		if [[ -f $d/pid && ! -L $d/pid ]]; then
			IFS= read -r old_pid <"$d/pid" || true
		fi
		if [[ $old_pid =~ ^[1-9][0-9]*$ ]]; then
			if ! kill -0 "$old_pid" 2>/dev/null; then
				rm -rf "$d"
			fi
		elif [[ -n $(find "$d" -maxdepth 0 -mmin +1 2>/dev/null) ]]; then
			rm -rf "$d"
		fi
	done
}

headers_file=""
token=""
basic_b64=""
if [[ -n $basic_file ]]; then
	check_dir "$(dirname "$basic_file")"
	check_regular_owned "--basic-file" "$basic_file"
	bmode=$(file_mode "$basic_file") || die "cannot read the mode of --basic-file $basic_file"
	if ((8#$bmode & 8#077)); then
		die "--basic-file $basic_file is accessible to group or others (mode $bmode); require mode 0600"
	fi
	basic_line=""
	IFS= read -r basic_line <"$basic_file" || true
	[[ -n $basic_line && ${#basic_line} -le 4096 && $basic_line =~ ^[A-Za-z0-9._~+@-]+:[A-Za-z0-9._~+-]+$ ]] ||
		die "--basic-file $basic_file must hold one client_id:secret line"
	basic_b64=$(printf '%s' "$basic_line" | base64 | tr -d '\n')
	basic_line=""
fi
if [[ -n $token_file ]]; then
	check_dir "$(dirname "$token_file")"
	check_regular_owned "--token-file" "$token_file"
	tmode=$(file_mode "$token_file") || die "cannot read the mode of --token-file $token_file"
	if ((8#$tmode & 8#077)); then
		die "--token-file $token_file is accessible to group or others (mode $tmode); require mode 0600"
	fi
	token=""
	line_count=0
	while IFS= read -r line || [[ -n $line ]]; do
		line_count=$((line_count + 1))
		if ((line_count == 1)); then
			token=$line
		elif [[ -n $line ]]; then
			die "--token-file $token_file must contain a single token line"
		fi
	done <"$token_file"
	[[ -n $token ]] || die "--token-file $token_file is empty"
	((${#token} <= 4096)) || die "--token-file $token_file token exceeds 4096 bytes"
	if [[ ! $token =~ ^[A-Za-z0-9._~+-]+$ ]]; then
		die "--token-file $token_file contains unsupported characters"
	fi
fi

"$repo/scripts/check-tools.sh" cats jq >/dev/null
command -v curl >/dev/null 2>&1 || die "curl: not found on PATH"

contract=${contract_arg:-$repo/api/openapi.yaml}
config_file=$repo/api/cats.yml
[[ -f $contract ]] || die "OpenAPI contract not found at $contract"
[[ -f $config_file ]] || die "CATS config not found at $config_file"

if ! curl -q --noproxy '*' --silent --show-error --fail --max-time 5 --output /dev/null "$server/livez"; then
	die "local server at $server is not reachable on /livez"
fi

if [[ -n $ref_data ]]; then
	check_regular_owned "--ref-data" "$ref_data"
fi

ensure_dir "$repo/.local"
ensure_dir "$repo/.local/test-out"
parent=$repo/.local/test-out/cats
ensure_dir "$parent"
sweep_stale_headers "$parent"

if [[ -n $token_file || -n $basic_file ]]; then
	# Stage under .hdr-stage.*, write pid and atomically rename to .hdr.* BEFORE
	# writing headers.yaml: a stage dir never holds a token, and a live .hdr.*
	# always has a pid file before any concurrent sweep can see it.
	tmp_hdr=$(mktemp -d "$parent/.hdr-stage.XXXXXX") || die "cannot create temporary headers directory under $parent"
	chmod 700 "$tmp_hdr"
	printf '%s\n' "$$" >"$tmp_hdr/pid"
	final_hdr="$parent/.hdr.${tmp_hdr##*.}"
	if [[ -e $final_hdr || -L $final_hdr ]]; then
		die "temporary headers path $final_hdr already exists"
	fi
	mv -n "$tmp_hdr" "$final_hdr"
	if [[ ! -d $final_hdr || -e $tmp_hdr ]]; then
		die "failed to publish temporary headers directory $final_hdr"
	fi
	tmp_hdr=$final_hdr
	headers_file=$tmp_hdr/headers.yaml
	{
		if [[ -n $token ]]; then
			# The API operations take the bearer. The OAuth endpoints and the
			# open ones are sent none: registration is open on a loopback server
			# and answers invalid_client to a bearer that is no enrollment token
			# (an empty Authorization header counts as one too).
			printf '/v1/*:\n  Authorization: "Bearer %s"\n' "$token"
		fi
		if [[ -n $basic_b64 ]]; then
			printf '/oauth/token:\n  Authorization: "Basic %s"\n' "$basic_b64"
		fi
	} >"$headers_file"
	token=""
	basic_b64=""
fi

out=$(mktemp -d "$parent/run.XXXXXX") || die "cannot create report directory under $parent"
chmod 700 "$out"
report_dir=$out/report
log_file=$out/cats.log

cmd=(
	cats
	--configFile "$config_file"
	--contract "$contract"
	--server "$server"
	--profile full
	--noEnvFile
	--no-checkUpdate
	--no-color
	--output "$report_dir"
)
if [[ -n $operations ]]; then
	cmd+=(--operationIds="$operations")
fi
if [[ -n $skip_operations ]]; then
	cmd+=(--skipOperationIds="$skip_operations")
fi
if [[ -n $fuzzers ]]; then
	cmd+=(--fuzzers="$fuzzers")
fi
if [[ -n $headers_file ]]; then
	cmd+=(--headers="$headers_file")
fi
if [[ -n $ref_data ]]; then
	cmd+=(--refData="$ref_data")
fi
if [[ -n $ignore_regex ]]; then
	cmd+=(--ignoreResponseRegex="$ignore_regex")
fi

rc=0
(
	cd "$out"
	exec env -u HTTP_PROXY -u HTTPS_PROXY -u ALL_PROXY -u NO_PROXY -u http_proxy -u https_proxy -u all_proxy -u no_proxy \
		"${cmd[@]}"
) >"$log_file" 2>&1 &
cats_pid=$!
wait "$cats_pid" || rc=$?
cats_pid=""

# Whatever umask CATS ran under, the report is for this user alone: it holds
# request headers (the bearer token among them).
chmod -R u=rwX,go= "$out" 2>/dev/null || die "cannot restrict the mode of $out"

summary_json=$report_dir/cats-summary-report.json
if [[ ! -f $summary_json ]]; then
	echo "cats: failed (exit $rc) without writing a summary report; see $log_file" >&2
	exit 1
fi

# CATS writes its counts as strings; ioErrors counts requests that never got an
# answer, runStatus is COMPLETED only when every selected fuzzer finished; a
# missing runStatus fails the run.
counts=$(jq -r '[(.totalTestsExecuted // .totalTests // 0 | tonumber), (.success // 0 | tonumber), (.warnings // 0 | tonumber), (.errors // 0 | tonumber), (.ioErrors // 0 | tonumber), (.runStatus // "MISSING")] | @tsv' "$summary_json" 2>/dev/null) ||
	die "could not parse $summary_json; see $log_file"
IFS=$'\t' read -r total passed warnings errors io_errors run_status <<<"$counts"

echo "cats: $total run, $passed passed, $errors failed, $warnings warnings (report: $report_dir)"

if ((errors > 0)); then
	jq -r '
		[.testCases[]? | select(.result == "error")]
		| .[:20][]
		| "  FAIL \(.id // "?") [\(.fuzzer // "?")] \((.httpMethod // "?") | ascii_upcase) \(.path // "?") -> \(.httpResponseCode // "?") (\(.resultReason // "error"))"
	' "$summary_json"
	if ((errors > 20)); then
		echo "  ... ($((errors - 20)) more failure(s); see $summary_json)"
	fi
	exit 1
fi

if ((total == 0)); then
	echo "cats: CATS ran no tests (no operation matched the selection?); see $log_file" >&2
	exit 1
fi

if ((io_errors > 0)) || [[ $run_status != COMPLETED ]]; then
	echo "cats: not a clean run: $io_errors I/O error(s), run status $run_status; see $log_file" >&2
	exit 1
fi

if ((rc != 0)); then
	echo "cats: exited $rc with 0 reported failures; see $log_file" >&2
	exit 1
fi
