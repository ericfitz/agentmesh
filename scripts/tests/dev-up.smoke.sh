#!/usr/bin/env bash
# Smoke test for scripts/dev-up.sh and scripts/dev-down.sh (run by
# `make dev-up-test`, which Task 24's release-check calls; it is not named
# *.test.sh, so `make check` does not cycle the real stack). Unlike the
# dev-db self-test it runs against the real local stack (compose project
# agentmesh-dev, the real ~/.keys and .local), because that stack is what it
# checks; local Docker Desktop runs are pre-approved. It leaves the stack up.
# It prints one line per case and a count. Each run writes to a fresh directory
# under .local/test-out/dev-up/ (printed first; nothing of earlier runs is
# deleted): the logs of every container instance (captured by id before each
# teardown), the compose configuration and the dev-up outputs, scanned for the
# four password keys. It prints no key value.
set -euo pipefail
set +xv

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
# Self-test of this script's guards only: AGENTMESH_SMOKE_SCRIPTS names a directory
# holding stand-ins for dev-up.sh, dev-down.sh and dev-db.sh, honored only with
# AGENTMESH_SMOKE_SELFTEST=1.
scripts_dir=$repo/scripts
if [[ -n ${AGENTMESH_SMOKE_SCRIPTS:-} ]]; then
	[[ ${AGENTMESH_SMOKE_SELFTEST:-} == 1 ]] || { echo "dev-up.smoke: AGENTMESH_SMOKE_SCRIPTS is set but AGENTMESH_SMOKE_SELFTEST is not 1" >&2; exit 1; }
	scripts_dir=$AGENTMESH_SMOKE_SCRIPTS
fi
dev_up=$scripts_dir/dev-up.sh
dev_down=$scripts_dir/dev-down.sh
dev_db=$scripts_dir/dev-db.sh
with_keys=$repo/scripts/with-keys.sh
compose_file=$repo/deploy/compose.yaml
keys_dir=$HOME/.keys
project=agentmesh-dev
all_keys=(AGENTMESH_DEV_PG_SUPER_PW AGENTMESH_TEST_PG_PW AGENTMESH_DEV_PG_OWNER_PW AGENTMESH_DEV_PG_APP_PW)

# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || { echo "dev-up.smoke: refused: see the line above" >&2; exit 1; }
"$repo/scripts/check-tools.sh" compose jq >/dev/null
command -v curl >/dev/null || { echo "dev-up.smoke: curl is not on PATH" >&2; exit 1; }

# The output directories are checked before anything is written: real
# directories owned by this user, never symlinks.
local_dir=$repo/.local
for d in "$local_dir" "$local_dir/test-out"; do
	[[ ! -L $d ]] || { echo "dev-up.smoke: refused: $d is a symlink" >&2; exit 1; }
	[[ -e $d ]] || mkdir "$d"
	[[ -d $d && -O $d ]] || { echo "dev-up.smoke: refused: $d is not a directory owned by you" >&2; exit 1; }
done
base_out=$local_dir/test-out/dev-up
[[ ! -L $base_out ]] || { echo "dev-up.smoke: refused: $base_out is a symlink" >&2; exit 1; }
[[ -e $base_out ]] || mkdir "$base_out"
[[ -d $base_out && -O $base_out ]] || { echo "dev-up.smoke: refused: $base_out is not a directory owned by you" >&2; exit 1; }
out_dir=$(mktemp -d "$base_out/run.XXXXXX")
chmod 700 "$out_dir"
echo "dev-up.smoke: output in $out_dir"
tmp=$(mktemp -d)
# The build-stage image of case 6 has a tag of its own for this run, and its removal is
# armed only once the build has created it.
build_tag=agentmesh-server-build:smoke-${out_dir##*.}
build_made=0
cleanup() {
	rm -rf "$tmp"
	if ((build_made)); then docker rmi "$build_tag" >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

run=0 passed=0 failed=0 failed_names=()
result() {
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

# compose ARGS...: docker compose on the real project; its configuration needs
# no secret value (a secret from the environment is named, not read, until a
# service that uses it is created).
compose() { docker compose -p "$project" -f "$compose_file" "$@"; }
cid() { compose ps -aq "$1" 2>/dev/null | head -n 1; }
# psql_super: psql as the superuser over the container's local socket; the
# statements come on standard input.
psql_super() { docker exec -i "$project-postgres-1" psql -X -q -t -A -v ON_ERROR_STOP=1 -U postgres -d "$1"; }

out="" rc=0
step() { # step LOGNAME ARGS...: runs a script, keeps its output in $out and the log file.
	local name=$1
	shift
	set +e
	out=$("$@" 2>&1)
	rc=$?
	set -e
	printf '%s\n' "$out" >"$out_dir/$name.log"
}

# capture LABEL: writes the logs of every container instance of the project, by
# container id, to the output directory; a failure is remembered for case 8.
capture_fail=0
capture() {
	local c name
	local ids
	ids=$(compose ps -aq 2>/dev/null) || { capture_fail=1; return 0; }
	for c in $ids; do
		name=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.service"}}' "$c" 2>/dev/null) || { capture_fail=1; continue; }
		docker logs "$c" >"$out_dir/$1-$name-${c:0:12}.log" 2>&1 || capture_fail=1
	done
}

# The first run: builds, applies and starts.
step dev-up-first bash "$dev_up"
first_rc=$rc
# The state-changing cases (teardown, lease SQL, certificate renewal) run only on a
# stack that started: a failed first start stops the suite here.
if ((first_rc != 0)); then
	echo "FAIL livez answers 200 over TLS with the local CA (the initial dev-up failed: exit $first_rc)"
	echo "dev-up.smoke: the initial startup failed; no further case is run (see $out_dir/dev-up-first.log)" >&2
	echo "1 run, 0 passed, 1 failed"
	exit 1
fi
ca=$repo/.local/tls/ca.crt
base=https://localhost:8421

# 1. TLS to the server.
ok=0
code=$(curl -sS --max-time 10 --cacert "$ca" -o /dev/null -w '%{http_code}' "$base/livez" 2>/dev/null || true)
set +e
curl -sS --max-time 10 -o /dev/null "$base/livez" >/dev/null 2>&1
noca=$?
set -e
[[ $first_rc -eq 0 && $code == 200 && $noca -ne 0 ]] && ok=1
result "livez answers 200 over TLS with the local CA, and the same request without it fails on the certificate" $ok

# 2. No token.
ok=0
hdr=$(curl -sS --max-time 10 --cacert "$ca" -D - -o /dev/null "$base/v1/whoami" 2>/dev/null | tr -d '\r' || true)
[[ $(head -n 1 <<<"$hdr") == HTTP*" 401"* ]] && grep -qi '^content-type: application/problem+json' <<<"$hdr" && ok=1
result "whoami with no token answers 401 as application/problem+json" $ok

# 3. Published on loopback only.
ok=0
p1=$(compose port server 8421 2>/dev/null || true)
p2=$(compose port postgres 5432 2>/dev/null || true)
[[ $p1 == 127.0.0.1:* && $p2 == 127.0.0.1:* ]] && ok=1
result "the server and postgres ports are published on 127.0.0.1 only" $ok

# 4. Mounts.
ok=1
server=$(cid server)
mounts_all=$(for c in $(compose ps -aq 2>/dev/null); do docker inspect --format '{{range .Mounts}}{{.Source}}|{{.Destination}}|{{.RW}}{{"\n"}}{{end}}' "$c"; done)
[[ -n $server ]] || ok=0
server_mounts=$(docker inspect --format '{{range .Mounts}}{{.Source}}|{{.Destination}}|{{.RW}}{{"\n"}}{{end}}' "${server:-none}" 2>/dev/null || true)
under_keys=$(grep -c "^$keys_dir/" <<<"$server_mounts" || true)
[[ $under_keys -eq 1 ]] || ok=0
grep -qx "$keys_dir/agentmesh-dev-server.key|/etc/agentmesh/tls/server.key|false" <<<"$server_mounts" || ok=0
! grep -q "^$keys_dir|" <<<"$mounts_all" || ok=0
! grep -q 'agentmesh-dev-ca.key' <<<"$mounts_all" || ok=0
mode=none
if m=$(stat -c %a "$keys_dir/agentmesh-dev-server.key" 2>/dev/null) && [[ $m =~ ^[0-7]{3,4}$ ]]; then mode=$m
elif m=$(stat -f %Lp "$keys_dir/agentmesh-dev-server.key" 2>/dev/null) && [[ $m =~ ^[0-7]{3,4}$ ]]; then mode=$m; fi
[[ $mode == 600 ]] || ok=0
result "the server mounts exactly one path under ~/.keys (the server key, read-only), no container mounts the keys directory or the CA key, and the key file is still mode 600" $ok

# 5. Digests.
ok=1
froms=$(grep -E '^FROM ' "$repo/deploy/Dockerfile" || true)
[[ -n $froms ]] || ok=0
while IFS= read -r line; do
	[[ -z $line || $line == *@sha256:* ]] || ok=0
done <<<"$froms"
# An image another service of the file builds locally (same tag) is local too.
unpinned=$(compose config --format json | jq -r '[.services[] | select(.build != null) | .image] as $local | .services | to_entries[] | select(.value.build == null) | select((.value.image | contains("@sha256:")) or ((.value.image) as $i | $local | index($i)) | not) | .key')
[[ -z $unpinned ]] || ok=0
result "every FROM of the Dockerfile and every image of the compose file that is not built locally is pinned by digest" $ok

# 6. A static binary in a shell-less image with CA roots.
ok=0
if docker build -q -f "$repo/deploy/Dockerfile" --target build -t "$build_tag" "$repo" >/dev/null 2>&1; then
	build_made=1
	vm=$(docker run --rm --entrypoint go "$build_tag" version -m /out/agentmesh-server 2>&1 || true)
	set +e
	docker run --rm --entrypoint /bin/sh agentmesh-server:dev -c true >/dev/null 2>&1
	sh1=$?
	docker run --rm --entrypoint /busybox/sh agentmesh-server:dev -c true >/dev/null 2>&1
	sh2=$?
	set -e
	tmpc=$(docker create agentmesh-server:dev)
	roots=$(docker cp "$tmpc:/etc/ssl/certs/ca-certificates.crt" - 2>/dev/null | tar -t 2>/dev/null || true)
	docker rm -f "$tmpc" >/dev/null 2>&1 || true
	grep -q 'CGO_ENABLED=0' <<<"$vm" && [[ $sh1 -ne 0 && $sh2 -ne 0 && $roots == *ca-certificates.crt* ]] && ok=1
fi
result "the binary is built with CGO_ENABLED=0, the final image has no shell and holds the CA roots" $ok

# 7. A second dev-up changes nothing; after dev-down the apply finds nothing to do.
ok=0
ids_before=$(for s in postgres schema-apply server; do cid "$s"; done)
step dev-up-second bash "$dev_up"
second_rc=$rc
ids_after=$(for s in postgres schema-apply server; do cid "$s"; done)
if ((second_rc == 0)) && [[ -n $ids_before && $ids_before == "$ids_after" ]]; then
	capture before-down
	step dev-down bash "$dev_down"
	down_rc=$rc
	step dev-up-third bash "$dev_up"
	third_rc=$rc
	apply_log=$(docker logs "$(cid schema-apply)" 2>&1 || true)
	((down_rc == 0 && third_rc == 0)) && [[ $apply_log == *", 0 statements"* ]] && ok=1
fi
result "a second dev-up exits 0 with the same containers; after dev-down and dev-up the schema apply reports 0 statements" $ok

# 9. Secrets by service, and the hardening.
ok=1
compose config --format json >"$out_dir/compose-config.json"
sec() { jq -c "[.services[\"$1\"].secrets // [] | .[] | .source] | sort" "$out_dir/compose-config.json"; }
[[ $(sec server) == '["pg_app_pw"]' && $(sec schema-apply) == '["pg_owner_pw"]' && $(sec postgres) == '["pg_super_pw"]' ]] || ok=0
envs=$tmp/envs.json
docker inspect "$(cid server)" "$(cid schema-apply)" "$(cid postgres)" --format '{{json .Config.Env}}' >"$envs" 2>/dev/null || ok=0
# The comparison runs where the values are loaded and prints nothing.
"$with_keys" "${all_keys[@]}" -- bash -c '
	envs=$1
	shift
	for n in "$@"; do
		if grep -q -F -f <(printf "%s\n" "${!n}") "$envs"; then exit 1; fi
	done' _ "$envs" "${all_keys[@]}" || ok=0
rm -f "$envs"
server=$(cid server)
srv_secrets=$(docker cp "$server:/run/secrets/." - 2>/dev/null | tar -t 2>/dev/null | sed 's|^\./||' | grep -v '^$' | sort | tr '\n' ' ' || true)
[[ $srv_secrets == *pg_app_pw* && $srv_secrets != *pg_owner_pw* && $srv_secrets != *pg_super_pw* ]] || ok=0
! grep -Eq '^[[:space:]]*"?trusted_proxies"?[[:space:]]*:' "$repo/deploy/server.yaml" || ok=0
! grep -q 'owner' <<<"$(docker inspect --format '{{range .Mounts}}{{.Source}} {{end}}' "${server:-none}" 2>/dev/null)" || ok=0
for svc in server schema-apply; do
	hc=$(docker inspect --format '{{.HostConfig.CapDrop}} {{.HostConfig.SecurityOpt}}' "$(cid "$svc")" 2>/dev/null || true)
	[[ $hc == "[ALL] [no-new-privileges:true]" ]] || ok=0
done
result "each service gets its own password secret alone, no container environment holds a key value, the server holds no owner secret or CA key, server.yaml has no trusted_proxies, and the server and the apply drop all capabilities and set no-new-privileges" $ok

# 10. A dead apply is never taken over by dev-up, and the test never overwrites
# a lease it does not own: the fixture lease is installed only on an idle row
# and only ever taken over under its own name.
ok=0
fixture=smoke-test-fixture
fix_ok=0
capture before-down2
step dev-down2 bash "$dev_down"
if ((rc == 0)) && bash "$dev_db" up >"$out_dir/dev-db-up.log" 2>&1; then
	if installed=$(psql_super agentmesh_dev 2>"$out_dir/fixture.err" <<SQL
UPDATE agentmesh_owner.schema_lease SET holder = '$fixture', expires_at = (SELECT clock_timestamp()) - interval '1 hour'
WHERE id = 1 AND holder IS NULL RETURNING holder;
SQL
	) && [[ $installed == "$fixture" ]]; then
		fix_ok=1
	else
		current=$(psql_super agentmesh_dev <<<"SELECT coalesce(holder, '(none)') FROM agentmesh_owner.schema_lease WHERE id = 1;" 2>/dev/null || true)
		echo "dev-up.smoke: case 10: the lease is not idle (holder: ${current:-unreadable}); it was left untouched" >&2
		if [[ $current == "$fixture" ]]; then
			echo "dev-up.smoke: a fixture lease from an earlier run is still held; run: scripts/dev-up.sh --take-over $fixture" >&2
		fi
	fi
fi
if ((fix_ok)); then
	step dev-up-dead bash "$dev_up"
	dead_rc=$rc
	dead_out=$out
	running=$(docker ps -q --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=server --filter status=running)
	# The take-over runs only after the plain dev-up has refused naming the fixture and no
	# server is running; otherwise the case fails without calling it (the fixture lease
	# stays: run scripts/dev-up.sh --take-over $fixture).
	if ((dead_rc != 0)) && [[ $dead_out == *"dev-up: the schema lease is held by $fixture and has expired"* &&
		$dead_out == *"--take-over $fixture"* && -z $running ]]; then
		step dev-up-takeover bash "$dev_up" --take-over "$fixture"
		((rc == 0)) && ok=1
	else
		echo "dev-up.smoke: case 10: the plain dev-up did not refuse as expected; no take-over was run. Recover with: scripts/dev-up.sh --take-over $fixture" >&2
	fi
fi
result "with an idle lease turned into an expired one held by $fixture, dev-up exits nonzero printing the holder line and the take-over command and starts no server, and --take-over $fixture then succeeds; a lease of anyone else is left untouched and fails the case" $ok

# 11. The development roles were made by the superuser, not through am_test_admin.
ok=0
member=$(psql_super postgres <<<"SELECT pg_has_role('am_test_admin', 'agentmesh_owner', 'MEMBER');" 2>/dev/null || true)
[[ $member == f ]] && ok=1
result "am_test_admin is not a member of agentmesh_owner" $ok

# 12. The certificate renewal mechanism, proved without touching the real certificate:
# (a) the running server's label equals the SHA-256 of .local/tls/server.crt; (b) the leaf
# the server presents is that file; (c) the configuration hash compose would store for
# the server changes when the fingerprint changes, and equals the running container's
# hash with the real one, so a renewed certificate recreates the server and an unchanged
# one does not. (compose up --dry-run was tried and reports a recreate in both cases, so
# `docker compose config --hash` is used instead; it reads the same configuration.)
ok=0
fp() { openssl x509 -noout -fingerprint -sha256 2>/dev/null | sed 's/.*=//'; }
crt=$repo/.local/tls/server.crt
file_sha=$(shasum -a 256 "$crt" | awk '{print $1}')
server=$(cid server)
label=$(docker inspect --format '{{index .Config.Labels "agentmesh.dev.tls-cert-sha256"}}' "${server:-none}" 2>/dev/null || true)
run_hash=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.config-hash"}}' "${server:-none}" 2>/dev/null || true)
served_fp=$(openssl s_client -connect 127.0.0.1:8421 -servername localhost </dev/null 2>/dev/null | fp || true)
file_fp=$(fp <"$crt" || true)
cfg_hash() {
	AGENTMESH_DEV_UID=$(id -u) AGENTMESH_DEV_GID=$(id -g) AGENTMESH_DEV_PG_PORT=55433 AGENTMESH_DEV_TLS_SHA256=$1 \
		compose config --hash server 2>/dev/null | awk '{print $2}'
}
same_hash=$(cfg_hash "$file_sha")
other_hash=$(cfg_hash "$(printf '%064d' 0)")
[[ $label == "$file_sha" && -n $served_fp && $served_fp == "$file_fp" && -n $run_hash &&
	$same_hash == "$run_hash" && -n $other_hash && $other_hash != "$run_hash" ]] && ok=1
result "the server's certificate label is the file's SHA-256, the served leaf is the file, and a different fingerprint would change the server's configuration hash (recreating it) while the real one leaves it equal" $ok

# 8. Logs: JSON, captured by container id for every instance, and free of the four keys.
ok=0
server=$(cid server)
capture final
docker logs "$server" >"$out_dir/server.log" 2>&1 || capture_fail=1
json_ok=1
[[ -s $out_dir/server.log ]] || json_ok=0
while IFS= read -r line; do
	[[ -z $line ]] || jq -e . >/dev/null 2>&1 <<<"$line" || json_ok=0
done <"$out_dir/server.log"
scan_ok=0
"$with_keys" --scan "$out_dir" "${all_keys[@]}" -- true >/dev/null 2>&1 && scan_ok=1
logs_ok=1
for svc in server schema-apply postgres; do
	compgen -G "$out_dir/final-$svc-*.log" >/dev/null || logs_ok=0
done
((json_ok && scan_ok && logs_ok && capture_fail == 0)) && ok=1
result "the server's log lines are JSON, every container instance's log was captured, and the logs, compose configuration and dev-up outputs hold none of the four keys" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
