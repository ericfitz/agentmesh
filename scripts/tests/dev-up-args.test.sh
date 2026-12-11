#!/usr/bin/env bash
# Unit test of scripts/dev-up.sh's argument and precondition checks, of the
# smoke test's stop-at-once guard and of the image builder pinning. Every case
# runs in a disposable copy of the project (scripts/, deploy/ and the Makefile
# in a temporary directory with its own .local/ and a synthetic certificate),
# with HOME a temporary directory and shims for docker, curl, openssl and id
# first on PATH that log every call. A guard that regressed would run inside
# that copy against the shims, never against this checkout, its certificates,
# the real stack or the real listener. The real certificate's fingerprint is
# compared before and after as a last check.
set -euo pipefail
set +xv

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
home=$tmp/home
shim=$tmp/shim
fx=$tmp/fx
mkdir -p "$home/.keys" "$shim" "$fx/.local/tls"
chmod 700 "$home/.keys"
cp -R "$repo/scripts" "$repo/deploy" "$repo/Makefile" "$fx/"
printf 'synthetic certificate, not a certificate\n' >"$fx/.local/tls/server.crt"
calls=$tmp/calls
: >"$calls"

cat >"$shim/id" <<'SH'
#!/usr/bin/env bash
case ${1:-} in
-u) echo "${SHIM_UID:-1000}" ;;
-g) echo "${SHIM_GID:-1000}" ;;
*) exit 2 ;;
esac
SH
cat >"$shim/docker" <<'SH'
#!/usr/bin/env bash
echo "docker $* [BUILDX_BUILDER=${BUILDX_BUILDER-unset} BUILDKIT_HOST=${BUILDKIT_HOST-unset}]" >>"$SHIM_CALLS"
case ${1:-} in
compose) [[ ${2:-} == version ]] && echo "Docker Compose version v5.8.1" ;;
info) exit "${SHIM_DOCKER_INFO_RC:-0}" ;;
esac
exit 0
SH
for t in curl openssl; do
	cat >"$shim/$t" <<SH
#!/usr/bin/env bash
echo "$t \$*" >>"\$SHIM_CALLS"
exit 0
SH
done
chmod +x "$shim"/*

# The state of the real .local/tls: the digest and name of every file in it.
tls_state() { find "$repo/.local/tls" -type f -exec shasum -a 256 {} + 2>/dev/null | sort || true; }
real_before=$(tls_state)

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

# in_fixture CMD...: runs CMD in the fixture's environment (HOME, shims, a local
# unix DOCKER_HOST, no inherited builder or context).
in_fixture() {
	env -u DOCKER_CONTEXT -u BUILDX_BUILDER -u BUILDKIT_HOST HOME="$home" PATH="$shim:$PATH" \
		DOCKER_HOST=unix:///nonexistent.sock SHIM_CALLS="$calls" "$@"
}
out="" rc=0
dev_up() {
	set +e
	out=$(in_fixture "$@" bash "$fx/scripts/dev-up.sh" "${ARGS[@]}" 2>&1)
	rc=$?
	set -e
}
no_side_effects() { [[ ! -s $calls && -z $(ls -A "$home/.keys") && $(ls -A "$fx/.local") == tls ]]; }

ARGS=()
ok=0
: >"$calls"
dev_up SHIM_UID=0
((rc != 0)) && [[ $out == *"user id is 0"* ]] && no_side_effects && ok=1
result "a host user id of 0 is refused, naming it, before any docker call, lock, key or certificate step" $ok

ok=0
: >"$calls"
dev_up SHIM_GID=0
((rc != 0)) && [[ $out == *"group id is 0"* ]] && no_side_effects && ok=1
result "a host group id of 0 is refused, naming it, before any docker call, lock, key or certificate step" $ok

ok=0
: >"$calls"
dev_up SHIM_DOCKER_INFO_RC=1
((rc != 0)) && [[ $out == *"Docker is not running"* && $out != *"is 0"* ]] && [[ -z $(ls -A "$home/.keys") ]] && ok=1
result "an ordinary user passes the root check and stops later, at the Docker precondition, with no lock or key" $ok

ok=0
ARGS=(--take-over 'Bad Holder')
: >"$calls"
dev_up
((rc != 0)) && [[ $out == *"must match"* ]] && no_side_effects && ok=1
result "a take-over holder outside the allow list is refused before any docker call" $ok

ok=0
ARGS=(--bogus)
: >"$calls"
dev_up
((rc != 0)) && [[ $out == *usage* ]] && no_side_effects && ok=1
result "an unknown argument is refused with the usage" $ok

# The smoke test stops at once when the initial startup fails: the stand-in dev-up
# refuses, the stand-ins for dev-down and dev-db must never run, and the only calls the
# shims may see are the tool check's `docker compose version`: no other docker call (so no
# exec, rmi, build or compose down), no curl and no openssl.
stand=$tmp/stand
mkdir "$stand"
printf '#!/usr/bin/env bash\necho "dev-up refused" >&2\nexit 1\n' >"$stand/dev-up.sh"
for n in dev-down dev-db; do
	printf '#!/usr/bin/env bash\necho "%s called" >>"%s/stand.calls"\nexit 0\n' "$n" "$tmp" >"$stand/$n.sh"
done
: >"$tmp/stand.calls"
: >"$calls"
set +e
smoke_out=$(in_fixture AGENTMESH_SMOKE_SELFTEST=1 AGENTMESH_SMOKE_SCRIPTS="$stand" bash "$fx/scripts/tests/dev-up.smoke.sh" 2>&1)
smoke_rc=$?
set -e
ok=0
unexpected=$(grep -v '^docker compose version ' "$calls" || true)
((smoke_rc != 0)) && [[ $smoke_out == *"initial startup failed"* && ! -s $tmp/stand.calls && -z $unexpected ]] &&
	[[ $(cat "$fx/.local/tls/server.crt") == "synthetic certificate, not a certificate" ]] && ok=1
[[ $ok == 1 ]] || printf 'dev-up-args.test: unexpected shim calls:\n%s\n' "$unexpected" >&2
result "a failed initial startup stops the smoke test at once: the only call is the tool check, so no teardown, database step, lease SQL, build removal or certificate change" $ok

# Image builds run on the validated local engine only.
ok=0
(
	export BUILDX_BUILDER=remote-x BUILDKIT_HOST=tcp://192.0.2.1:1234 DOCKER_HOST=unix:///nonexistent.sock
	# shellcheck disable=SC1091
	. "$repo/scripts/docker-endpoint.sh"
	pin_docker_endpoint && [[ $BUILDX_BUILDER == default && -z ${BUILDKIT_HOST+x} ]]
) && ok=1
result "pin_docker_endpoint replaces an inherited BUILDX_BUILDER with default and clears BUILDKIT_HOST" $ok

ok=0
: >"$calls"
set +e
make_out=$(env BUILDX_BUILDER=remote-x BUILDKIT_HOST=tcp://192.0.2.1:1234 HOME="$home" PATH="$shim:$PATH" DOCKER_HOST=unix:///nonexistent.sock SHIM_CALLS="$calls" make -C "$fx" image 2>&1)
make_rc=$?
set -e
((make_rc == 0)) && grep -q '^docker build .*\[BUILDX_BUILDER=default BUILDKIT_HOST=unset\]$' "$calls" && ok=1
[[ $ok == 1 ]] || printf 'dev-up-args.test: make image: %s\n%s\n' "$make_out" "$(cat "$calls")" >&2
result "make image builds with BUILDX_BUILDER=default and no BUILDKIT_HOST whatever the caller set" $ok

# Every script that builds pins the endpoint (and so the builder) before its first build.
ok=1
for f in scripts/dev-up.sh scripts/tests/dev-up.smoke.sh Makefile; do
	pin_line=$(grep -n 'pin_docker_endpoint' "$repo/$f" | head -n 1 | cut -d: -f1 || true)
	build_line=$(grep -nE 'docker build|compose build|build server' "$repo/$f" | grep -v '^[0-9]*:#' | head -n 1 | cut -d: -f1 || true)
	if ! [[ -n $pin_line && -n $build_line ]] || ((pin_line > build_line)); then
		ok=0
		echo "dev-up-args.test: $f builds before it pins the endpoint" >&2
	fi
done
result "dev-up.sh, the smoke test and the Makefile image target each pin the Docker endpoint before their first build" $ok

# Last check: nothing outside the fixture changed.
ok=0
[[ $(tls_state) == "$real_before" ]] && ok=1
result "the real certificate and .local/tls are unchanged by this test" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
