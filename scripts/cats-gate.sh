#!/usr/bin/env bash
# make cats: fuzzes the API with CATS (16.0.0 or newer) against the server
# binary on the local Postgres, with nothing for the caller to set up.
#
#   scripts/cats-gate.sh
#
# A run does, in order:
#   1. checks its inputs (api/cats-operations.txt names only operationIds of
#      api/openapi.yaml) and tools, before anything starts;
#   2. scripts/dev-db.sh up, then builds the server and tools/catsrun;
#   3. makes a throwaway run on the local Postgres (an amtest_<run id> owner
#      schema, runtime role and login: tools/catsrun, through scripts/with-keys.sh)
#      and applies the schema to it as its owner, then raises the ids of the
#      run's tables far above small integers (scopes keep theirs);
#   4. writes a bootstrap file that declares one administrator agent whose
#      secret file is mode 600 in the run's temporary directory plus one
#      private_key_jwt agent with an ephemeral Ed25519 keypair (private key kept
#      in memory only), and starts the server on a free loopback port with that
#      file;
#   5. (the bootstrap file also declares one scope, cats-scope, the first scope
#      of the fresh schema: api/cats-refdata.yml names it by id 1) obtains a token for the administrator with the client_credentials grant
#      (the credentials go to curl in a mode-600 curl config file, never on a
#      command line);
#   6. runs scripts/cats.sh over a derived OpenAPI spec with RequestId inlined
#      (restoring EmptyStringsInHeaders, OnlySpacesInHeaders and RemoveHeaders
#      under CATS 16 / OpenAPI 3.1): the private_key_jwt profile on issueToken
#      (happy path with a fresh signed assertion, then negative fuzzers), every
#      operation of api/cats-operations.txt with api/cats-gate-fuzzers.txt
#      (splitting updateTask and editMemory so only their NullValuesInFields
#      sub-phases carry a narrowed ignoreResponseRegex,
#      fronting claimTask/releaseTask with catsrun task-proxy for fresh tasks,
#      running a second createTask phase for top-level before, and deleteChannel
#      alone), and every
#      other operation of the contract with HappyPath alone (501);
#      With CATS_OPS set, only the phases of those operations run, each over
#      those operations alone, and the 501 phase is left out;
#   7. prints "cats-gate: N run, P passed, F failed, W warnings" over all phases,
#      then the failing test names cats.sh printed. Exit 0 when no phase
#      failed, 1 otherwise, 2 for a refused command line.
# The full CATS report holds the administrator's bearer token and local paths:
# scripts/cats.sh writes it mode 600 under .local/test-out/cats/ (ignored), never
# under a tracked path.
#
# State: every run has its own run id (so its own schema, owner, role and
# login), temporary directory and port. The trap (EXIT, HUP, INT, QUIT, TERM)
# stops the server, drops the run (scripts/db-reset.sh with that run id) and
# removes the temporary directory, in that order; a second signal during it is
# ignored. Overlapping runs on one machine are kept apart by the run-scoped schema and a free port each. A
# run killed outright (SIGKILL) leaves its directory, its server (and task-proxy
# if killed during claim-release) and its run:
# the next run removes the directory of a dead gate, and make db-reset drops the
# stale run; stop any leftover server or task-proxy by hand.
set -euo pipefail
set +xv
set +a
umask 077

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

die() {
	echo "cats-gate: $*" >&2
	exit 1
}

(($# == 0)) || {
	echo "cats-gate: takes no argument (got $#)" >&2
	exit 2
}

ops_file=$repo/api/cats-operations.txt
contract=$repo/api/openapi.yaml
[[ -f $ops_file ]] || die "$ops_file not found"
[[ -f $contract ]] || die "$contract not found"

# 1. Inputs and tools, before anything starts.
ops=()
bad=()
while IFS= read -r line || [[ -n $line ]]; do
	[[ -n $line ]] || continue
	if [[ ! $line =~ ^[a-zA-Z][a-zA-Z0-9_]{0,63}$ ]]; then
		bad+=("'$line' (not an operationId)")
	elif ! grep -qE "^[[:space:]]+operationId: $line\$" "$contract"; then
		bad+=("$line (not in api/openapi.yaml)")
	else
		ops+=("$line")
	fi
done <"$ops_file"
((${#bad[@]} == 0)) || die "api/cats-operations.txt: ${bad[*]}"
((${#ops[@]} > 0)) || die "api/cats-operations.txt names no operation"
dups=$(printf '%s\n' "${ops[@]}" | sort | uniq -d | paste -sd, -)
[[ -z $dups ]] || die "api/cats-operations.txt lists an operation twice: $dups"
ops_csv=$(IFS=,; echo "${ops[*]}")

# CATS_OPS (operationIds, separated by commas or spaces) narrows the run to
# those operations: make check sets it to the operations a change reaches
# (tools/affected). Unset or empty, every operation is fuzzed, and the 501
# phase runs.
only=()
if [[ -n ${CATS_OPS:-} ]]; then
	read -r -a only <<<"${CATS_OPS//,/ }"
	for op in ${only[@]+"${only[@]}"}; do
		[[ $op =~ ^[A-Za-z][A-Za-z0-9]*$ ]] || die "CATS_OPS: '$op' is not an operationId"
		grep -qE "^[[:space:]]+operationId: $op\$" "$contract" || die "CATS_OPS: '$op' is not an operationId of api/openapi.yaml"
	done
fi
# pick OP...: those of the operations this run fuzzes, comma separated.
pick() {
	local op out=""
	for op in "$@"; do
		if ((${#only[@]} == 0)) || [[ " ${only[*]} " == *" $op "* ]]; then out+=${out:+,}$op; fi
	done
	echo "$out"
}
if [[ -z $(pick "${ops[@]}") ]]; then
	echo "cats-gate: none of the operations in CATS_OPS is fuzzed (api/cats-operations.txt); nothing to run"
	exit 0
fi

# The slice phase's fuzzers: api/cats-gate-fuzzers.txt, one name per line.
fz_file=$repo/api/cats-gate-fuzzers.txt
[[ -f $fz_file ]] || die "$fz_file is missing"
fuzzers=()
while IFS= read -r line; do
	line=${line%%#*}
	line=${line//[[:space:]]/}
	[[ -n $line ]] && fuzzers+=("$line")
done <"$fz_file"
((${#fuzzers[@]} > 0)) || die "api/cats-gate-fuzzers.txt names no fuzzer"
fz_dups=$(printf '%s\n' "${fuzzers[@]}" | sort | uniq -d | paste -sd' ' -)
[[ -z $fz_dups ]] || die "api/cats-gate-fuzzers.txt lists a fuzzer twice: $fz_dups"
fuzzers_csv=$(IFS=,; echo "${fuzzers[*]}")

"$repo/scripts/check-tools.sh" cats jq >/dev/null
# Every fuzzer of the file must be one this CATS knows (it ignores a wrong name).
# The JSON listing names each fuzzer with a "Fuzzer" suffix that --fuzzers omits.
# CATS 16 changed the text listing's layout, so read the JSON one.
known=$(cats list --fuzzers -j 2>/dev/null | jq -r '.[].fuzzers[].name | sub("Fuzzer$"; "")') ||
	die "cats list --fuzzers -j: no JSON fuzzer list from this CATS"
[[ -n $known ]] || die "cats list --fuzzers -j: listed no fuzzers"
unknown=()
for f in "${fuzzers[@]}"; do
	grep -qxF -- "$f" <<<"$known" || unknown+=("$f")
done
((${#unknown[@]} == 0)) || die "api/cats-gate-fuzzers.txt: not a fuzzer of this CATS: ${unknown[*]}"
for tool in go curl perl; do
	command -v "$tool" >/dev/null 2>&1 || die "$tool: not found on PATH"
done

# ensure_dir D: a real directory of this user, mode 700 when created.
ensure_dir() {
	local d=$1
	[[ ! -L $d ]] || die "$d is a symlink; refusing to use it"
	[[ ! -e $d || -d $d ]] || die "$d exists and is not a directory"
	[[ -e $d ]] || mkdir -m 700 "$d" || die "cannot create $d"
	[[ -O $d ]] || die "$d is not owned by you"
}
ensure_dir "$repo/.local"
ensure_dir "$repo/.local/test-out"
gate_dir=$repo/.local/test-out/cats-gate
ensure_dir "$gate_dir"

# The run directories of gates that no longer exist hold a secret file: remove
# them. A directory that names a live process is kept; one with no pid file is
# kept for a day.
for d in "$gate_dir"/run.*; do
	[[ -d $d && ! -L $d && -O $d ]] || continue
	old_pid=""
	if [[ -f $d/pid && ! -L $d/pid ]]; then
		IFS= read -r old_pid <"$d/pid" || true
	fi
	if [[ $old_pid =~ ^[1-9][0-9]*$ ]] && ! kill -0 "$old_pid" 2>/dev/null; then
		rm -rf "$d"
	elif [[ -z $old_pid && -n $(find "$d" -maxdepth 0 -mmin +1440) ]]; then
		rm -rf "$d"
	fi
done

tmp=$(mktemp -d "$gate_dir/run.XXXXXX") || die "cannot create a run directory under $gate_dir"
chmod 700 "$tmp"
printf '%s\n' "$$" >"$tmp/pid"

server_pid=""
proxy_pid=""
cats_pid=""

# stop_pid PID: TERM, a bounded wait, then KILL.
stop_pid() {
	local pid=$1 i=0
	kill -TERM "$pid" 2>/dev/null || return 0
	while ((i < 50)) && kill -0 "$pid" 2>/dev/null; do
		sleep 0.1
		i=$((i + 1))
	done
	if kill -0 "$pid" 2>/dev/null; then
		kill -KILL "$pid" 2>/dev/null || true
	fi
	wait "$pid" 2>/dev/null || true
}

# shellcheck disable=SC2329 # run by the trap below
cleanup() {
	local rc=$? drop_failed=0
	trap '' HUP INT QUIT TERM
	if [[ -n $cats_pid ]]; then
		stop_pid "$cats_pid"
		cats_pid=""
	fi
	if [[ -n $proxy_pid ]]; then
		stop_pid "$proxy_pid"
		proxy_pid=""
	fi
	if [[ -n $server_pid ]]; then
		stop_pid "$server_pid"
		server_pid=""
	fi
	if [[ -f $tmp/run-id ]]; then
		local id=""
		IFS= read -r id <"$tmp/run-id" || true
		if [[ $id =~ ^r[0-9a-z]{11}$ ]]; then
			if ! DB_RESET_RUN=$id DB_RESET_RUN_GIVEN=1 AGENTMESH_TEST_ENGINES=postgres \
				"$repo/scripts/db-reset.sh" --no-preflight >/dev/null 2>&1; then
				echo "cats-gate: could not drop the run $id; run: make db-reset RUN=$id" >&2
				drop_failed=1
			fi
		fi
	fi
	if [[ -d $tmp && ! -L $tmp ]]; then
		rm -rf "$tmp"
	fi
	# A run left in the database is a failure, whatever CATS said.
	if ((drop_failed && rc == 0)); then
		exit 1
	fi
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 131' QUIT
trap 'exit 143' TERM

# 2. The database, the binaries.
"$repo/scripts/dev-db.sh" up
bin=$tmp/bin
mkdir -m 700 "$bin"
(
	cd "$repo"
	CGO_ENABLED=0 go build -o "$bin/agentmesh-server" ./cmd/agentmesh-server
	CGO_ENABLED=0 go build -o "$bin/catsrun" ./tools/catsrun
) || die "go build failed"

# A free loopback port (another process could take it before the server does;
# the server then fails to start and the run says so).
port=$(perl -MIO::Socket::INET -e '
	my $s = IO::Socket::INET->new(Listen => 1, LocalAddr => "127.0.0.1", LocalPort => 0, Proto => "tcp") or die "no port\n";
	print $s->sockport;') || die "cannot find a free port"
[[ $port =~ ^[0-9]+$ ]] || die "cannot find a free port"
server_url=http://127.0.0.1:$port

# Derived OpenAPI spec for CATS (RequestId header $ref inlined so CATS 16 runs
# EmptyStringsInHeaders, OnlySpacesInHeaders and RemoveHeaders under 3.1.0), and
# an ephemeral Ed25519 private_key_jwt client (private key never written to disk).
"$bin/catsrun" cats-spec --in "$contract" --out "$tmp/openapi-cats.yaml" ||
	die "could not prepare derived CATS OpenAPI spec"
"$bin/catsrun" jwt-client --client cats-jwt --aud "$server_url/oauth/token" \
	--jwk-out "$tmp/jwt-identity.yaml" --refdata-out "$tmp/refdata-jwt.yml" ||
	die "could not generate ephemeral private_key_jwt client"

# 4 (first half). The administrator (Basic) and the ephemeral private_key_jwt client.
admin_name=cats-admin
admin_secret=amsec_$(head -c 48 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n')
printf '%s\n' "$admin_secret" >"$tmp/admin.secret"
chmod 600 "$tmp/admin.secret"
{
	cat <<YAML
version: 1
scopes:
  - name: cats-scope
identities:
  - name: $admin_name
    kind: agent
    secret_file: '$tmp/admin.secret'
YAML
	cat "$tmp/jwt-identity.yaml"
	cat <<YAML
admins:
  - identity: $admin_name
YAML
} >"$tmp/bootstrap.yaml"
chmod 600 "$tmp/bootstrap.yaml"

# 3. The run: its owner, schema, role and login, and the two configurations.
"$repo/scripts/with-keys.sh" --scan "$tmp" AGENTMESH_TEST_PG_PW -- \
	"$bin/catsrun" create --dir "$tmp" --listen "127.0.0.1:$port" --bootstrap-file "$tmp/bootstrap.yaml" >/dev/null ||
	die "could not create the database run"

# The server reads AGENTMESH_SERVER_* variables: none of the caller's reach it.
server_env=(env)
while IFS= read -r v; do
	[[ $v == AGENTMESH_SERVER_* ]] && server_env+=(-u "$v")
done < <(compgen -e)

if ! "${server_env[@]}" "$bin/agentmesh-server" admin schema apply --config "$tmp/apply.yaml" >"$tmp/apply.log" 2>&1; then
	tail -n 20 "$tmp/apply.log" >&2
	die "admin schema apply failed"
fi

# CATS' RandomResources sometimes draws a small integer, which would hit a real
# row of a fresh schema: the ids the paths name start far above, before anything
# is seeded. Scopes keep theirs: api/cats-refdata.yml names scope 1. Only this
# run's schema changes, and the trap drops it.
# shellcheck source=scripts/lib/pg-target.sh
. "$repo/scripts/lib/pg-target.sh"
# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
resolve_pg_target "$repo" || die "could not resolve Postgres target"
pin_docker_endpoint || die "refused: see the line above"
schema=$(sed -n "s/^db_owner: '\(.*\)'\$/\1/p" "$tmp/apply.yaml")
pg=$(docker ps -q --filter "label=com.docker.compose.project=$pg_project" --filter label=com.docker.compose.service=postgres)
[[ -n $schema ]] || die "no db_owner line in apply.yaml: the run's schema has no name"
[[ -n $pg ]] || die "no running postgres container in compose project $pg_project"
for table in identities channels tasks memories sessions enroll_tokens; do
	echo "ALTER TABLE $schema.$table ALTER COLUMN id RESTART WITH 4000000000000000;"
done | docker exec -i "$pg" psql -X -q -v ON_ERROR_STOP=1 -U postgres -d agentmesh_test >/dev/null ||
	die "could not raise the ids of the run"

# 4 (second half). The server.
"${server_env[@]}" "$bin/agentmesh-server" serve --config "$tmp/serve.yaml" >"$tmp/server.log" 2>&1 &
server_pid=$!
ready=0
for _ in $(seq 1 300); do
	if ! kill -0 "$server_pid" 2>/dev/null; then
		tail -n 20 "$tmp/server.log" >&2
		server_pid=""
		die "the server stopped before it answered"
	fi
	# The server's own line with its bound address: unlike an answer on the
	# port, it cannot come from another process that took the port.
	if grep -qF "\"address\":\"127.0.0.1:$port\"" "$tmp/server.log"; then
		ready=1
		break
	fi
	sleep 0.2
done
((ready)) || die "the server did not log that it serves on $server_url within 60 seconds"

# 5. The token. The credentials are in a curl config file, never on a command line.
cat >"$tmp/token.curl" <<CURL
url = "$server_url/oauth/token"
user = "$admin_name:$admin_secret"
data = "grant_type=client_credentials"
max-time = 15
CURL
chmod 600 "$tmp/token.curl"
# The token endpoint takes the client's own credentials (Basic), not the bearer.
printf '%s:%s\n' "$admin_name" "$admin_secret" >"$tmp/basic"
chmod 600 "$tmp/basic"
admin_secret=""
token=$(curl -q --noproxy '*' --silent --show-error --fail -K "$tmp/token.curl" | jq -r '.access_token // empty') ||
	die "the token request for $admin_name failed"
rm -f "$tmp/token.curl"
[[ $token == amtok_* ]] || die "the token endpoint answered no amtok_ access token"
printf '%s\n' "$token" >"$tmp/token"
chmod 600 "$tmp/token"
token=""

# The task operations need a task list, and CATS' own channel is a chat one:
# one list, a task each for updateTask (claimed and with a comment so reads
# exercise non-empty comments and PATCH fuzzes status/owner/leased_until/after),
# parent/sibling anchors, claimTask and releaseTask (proxied to fresh tasks per
# request), references and blocks targets, deferTask/undeferTask, and deleteTask.
printf 'header = "Authorization: Bearer %s"\n' "$(cat "$tmp/token")" >"$tmp/auth.curl"
# post PATH BODY [MEMBER]: the positive integer id (or MEMBER) of what the
# request made or changed.
post() {
	local id
	id=$(curl -q --noproxy '*' --silent --show-error --fail --max-time 15 -K "$tmp/auth.curl" \
		-H 'Content-Type: application/json' -d "$2" "$server_url$1" | jq -er ".${3:-id}") || return 1
	[[ $id =~ ^[1-9][0-9]*$ ]] || die "unexpected id from $1"
	printf '%s\n' "$id"
}
admin_id=$(curl -q --noproxy '*' --silent --show-error --fail --max-time 15 -K "$tmp/auth.curl" \
	"$server_url/v1/whoami" | jq -er '.id') || die "could not read admin id from /v1/whoami"
[[ $admin_id =~ ^[1-9][0-9]*$ ]] || die "unexpected admin id from /v1/whoami"
list=$(post /v1/channels '{"name":"general/cats-tasks","kind":"tasks"}') || die "could not create the task list"
tasks=()
for _ in update claim release target blocked defer delete parent sibling; do
	tasks+=("$(post "/v1/channels/$list/tasks" '{"subject":"cats"}')") || die "could not create a task"
done
# Claim @UPDATE_TASK@ (with future lease) and add a comment to it.
post "/v1/channels/$list/tasks/${tasks[0]}/claim" '{"leased_until":"2099-01-01T00:00:00.000Z"}' >/dev/null || die "could not claim update task"
post "/v1/channels/$list/tasks" "{\"subject\":\"cats-comment\",\"comment\":true,\"parent\":${tasks[0]}}" >/dev/null || die "could not create a comment"
# The memory operations need a memory channel, a memory to edit and read and
# one to delete.
notes=$(post /v1/channels '{"name":"general/cats-notes","kind":"memory"}') || die "could not create the memory channel"
memories=()
for _ in edit delete; do
	memories+=("$(post "/v1/channels/$notes/memories" '{"content":"cats"}')") || die "could not create a memory"
done
# The management operations change, delete and retire what they name: each gets
# a target nothing else uses (one channel to change, one to delete, a scope to
# mark done, a done scope to retire, an identity for the ACL entry).
managed=$(post /v1/channels '{"name":"general/cats-managed","kind":"chat"}') || die "could not create the channel to manage"
message=$(post "/v1/channels/$managed/messages" '{"content":"cats"}' seq) || die "could not send the message to redact"
doomed=$(post /v1/channels '{"name":"general/cats-doomed","kind":"chat"}') || die "could not create the channel to delete"
member=$(post /v1/identities '{"name":"cats-member","kind":"agent"}' identity.id) || die "could not create the ACL identity"
done_scope=$(post /v1/scopes '{"name":"cats-done"}') || die "could not create the scope to mark done"
retire_scope=$(post /v1/scopes '{"name":"cats-retire"}') || die "could not create the scope to retire"
post "/v1/scopes/$retire_scope/done" '' >/dev/null || die "could not mark the scope to retire done"
rm -f "$tmp/auth.curl"
sed -e "s/\"@ADMIN_ID@\"/$admin_id/g" \
	-e "s/\"@TASK_LIST@\"/$list/g" -e "s/\"@UPDATE_TASK@\"/${tasks[0]}/g" -e "s/\"@CLAIM_TASK@\"/${tasks[1]}/g" \
	-e "s/\"@RELEASE_TASK@\"/${tasks[2]}/g" -e "s/\"@TARGET_TASK@\"/${tasks[3]}/g" -e "s/\"@BLOCKED_TASK@\"/${tasks[4]}/g" \
	-e "s/\"@DEFER_TASK@\"/${tasks[5]}/g" -e "s/\"@DELETE_TASK@\"/${tasks[6]}/g" \
	-e "s/\"@PARENT_TASK@\"/${tasks[7]}/g" -e "s/\"@SIBLING_TASK@\"/${tasks[8]}/g" \
	-e "s/\"@MEMORY_CHANNEL@\"/$notes/g" -e "s/\"@EDIT_MEMORY@\"/${memories[0]}/g" -e "s/\"@DELETE_MEMORY@\"/${memories[1]}/g" \
	-e "s/\"@MANAGED_CHANNEL@\"/$managed/g" -e "s/\"@REDACT_SEQ@\"/$message/g" -e "s/\"@DOOMED_CHANNEL@\"/$doomed/g" \
	-e "s/\"@MEMBER_ID@\"/$member/g" -e "s/\"@DONE_SCOPE@\"/$done_scope/g" -e "s/\"@RETIRE_SCOPE@\"/$retire_scope/g" \
	"$repo/api/cats-refdata.yml" >"$tmp/refdata.yml"
# Second refData for createTask fuzzing `before` at the top level (mutually
# exclusive with parent's non-top-level children), scoped to the POST block.
sed -e '/^"POST \/v1\/channels\/{channel_id}\/tasks":$/,/^$/{s/parent: '"${tasks[7]}"'/parent: cats_remove_field/; s/before: cats_remove_field/before: '"${tasks[8]}"'/;}' \
	"$tmp/refdata.yml" >"$tmp/refdata-before.yml"

# 6. Fuzz. Each phase's output is kept and printed; its counts are summed.
total=0 passed=0 failed=0 warnings=0 status=0
run_cats_phase() {
	local label=$1 target_url=$2 rc=0 line i
	local -a want
	shift 2
	# Its --operations are narrowed to those this run fuzzes; with none left
	# the phase does not run.
	local -a args=("$@")
	for i in "${!args[@]}"; do
		[[ ${args[i]} == --operations ]] || continue
		IFS=, read -r -a want <<<"${args[i + 1]}"
		args[i + 1]=$(pick ${want[@]+"${want[@]}"})
		[[ -n ${args[i + 1]} ]] || return 0
	done
	set -- "${args[@]}"
	"$repo/scripts/cats.sh" --server "$target_url" --contract "$tmp/openapi-cats.yaml" "$@" >"$tmp/phase.out" 2>&1 &
	cats_pid=$!
	wait "$cats_pid" || rc=$?
	cats_pid=""
	sed "s/^/[$label] /" "$tmp/phase.out"
	line=$(grep -m 1 -E '^cats: [0-9]+ run, [0-9]+ passed, [0-9]+ failed, [0-9]+ warnings' "$tmp/phase.out" || true)
	if [[ $line =~ ^cats:\ ([0-9]+)\ run,\ ([0-9]+)\ passed,\ ([0-9]+)\ failed,\ ([0-9]+)\ warnings ]]; then
		total=$((total + BASH_REMATCH[1]))
		passed=$((passed + BASH_REMATCH[2]))
		failed=$((failed + BASH_REMATCH[3]))
		warnings=$((warnings + BASH_REMATCH[4]))
	else
		echo "cats-gate: [$label] scripts/cats.sh printed no summary line" >&2
		status=1
	fi
	((rc == 0)) || status=1
}
phase() {
	local label=$1
	shift
	run_cats_phase "$label" "$server_url" --token-file "$tmp/token" --basic-file "$tmp/basic" \
		--ref-data "$tmp/refdata.yml" "$@"
}
# Split out the operations that use narrowed per-fuzzer ignoreResponseRegex or
# the fresh-task proxy, and deleteChannel (beside the creates CATS sends every
# create again, with its taken name, before the delete), so the main slice and HappyPath run with zero ignores.
main_ops=()
for op in "${ops[@]}"; do
	case $op in
	updateTask | editMemory | claimTask | releaseTask | deleteChannel) ;;
	*) main_ops+=("$op") ;;
	esac
done
base_fuzzers=()
for f in "${fuzzers[@]}"; do
	case $f in
	NullValuesInFields) ;;
	*) base_fuzzers+=("$f") ;;
	esac
done
base_fuzzers_csv=$(IFS=,; echo "${base_fuzzers[*]}")

# private_key_jwt profile on POST /oauth/token (no Authorization header):
# Run immediately after server startup so the freshly signed 5-minute assertion
# cannot expire during the longer slice phase. HappyPath runs alone first while
# the single-use jti is unspent; then the negative fuzzers that expect 400
# (omitting 2xx-expecting fuzzers such as OnlyRequiredFields, RemoveFields, and
# header fuzzers that fail 401 once the single-use jti is spent or auth params
# are dropped) exercise malformed/extra/duplicate/bad-content-type requests
# carrying client_id + client_assertion_type + client_assertion.
run_cats_phase "jwt happy" "$server_url" --ref-data "$tmp/refdata-jwt.yml" --operations issueToken --fuzzers HappyPath
jwt_neg_fuzzers="DummyContentTypeHeaders,DuplicateKeysFields,EmptyBody,MassAssignment,NewFields,NullBody,ReplacePrimitivesWithObjectsFields,UnsupportedContentTypesHeaders"
run_cats_phase "jwt negative" "$server_url" --ref-data "$tmp/refdata-jwt.yml" --operations issueToken --fuzzers "$jwt_neg_fuzzers"
phase "slice" --operations "$(pick "${main_ops[@]}")" --fuzzers "$fuzzers_csv"
phase "patch" --operations updateTask,editMemory --fuzzers "$base_fuzzers_csv"
phase "updateTask-nulls" --operations updateTask --fuzzers NullValuesInFields \
	--ignore-response-regex '"errors":\[\{"member":"subject","reason":"wrong_type"\}\]|"errors":\[\{"member":"status","reason":"cannot be removed"\}\]|"errors":\[\{"member":"owner","reason":"must be a live agent or human you can see"\}\]'
phase "editMemory-nulls" --operations editMemory --fuzzers NullValuesInFields \
	--ignore-response-regex '"errors":\[\{"member":"content","reason":"wrong_type"\}\]'

# Start the loopback task-proxy solely for claimTask and releaseTask so each
# authorized request hits a freshly created pending or claimed task.
sel=$(pick claimTask releaseTask)
if [[ -n $sel ]]; then
	kill -0 "$server_pid" 2>/dev/null || die "server exited before claim-release phase"
	"$bin/catsrun" task-proxy --upstream "$server_url" --list "$list" \
		--claim-id "${tasks[1]}" --release-id "${tasks[2]}" \
		--token-file "$tmp/token" --port-file "$tmp/proxy.addr" >"$tmp/proxy.log" 2>&1 &
	proxy_pid=$!
	proxy_addr=""
	for _ in $(seq 1 100); do
		if ! kill -0 "$proxy_pid" 2>/dev/null; then
			tail -n 20 "$tmp/proxy.log" >&2
			proxy_pid=""
			die "task-proxy stopped before it answered"
		fi
		if [[ -s $tmp/proxy.addr ]]; then
			IFS= read -r proxy_addr <"$tmp/proxy.addr" || true
			[[ -n $proxy_addr ]] && break
		fi
		sleep 0.1
	done
	[[ -n $proxy_addr ]] || die "task-proxy did not publish its listen address"
	proxy_url="http://$proxy_addr"
	run_cats_phase "claim-release" "$proxy_url" --token-file "$tmp/token" \
		--ref-data "$tmp/refdata.yml" --operations "$sel" --fuzzers "$fuzzers_csv"
	stop_pid "$proxy_pid"
	proxy_pid=""
fi

run_cats_phase "createTask-before" "$server_url" --token-file "$tmp/token" \
	--ref-data "$tmp/refdata-before.yml" --operations createTask --fuzzers "$fuzzers_csv"
phase "deleteChannel" --operations deleteChannel --fuzzers "$fuzzers_csv"
((${#only[@]} > 0)) || phase "501 only" --skip-operations "$ops_csv" --fuzzers HappyPath

echo "cats-gate: $total run, $passed passed, $failed failed, $warnings warnings"
exit "$status"
