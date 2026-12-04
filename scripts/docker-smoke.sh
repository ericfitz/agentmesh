#!/usr/bin/env bash
# Builds the Docker image and proves its claims: the exit codes of a bad configuration, the version, the non-root
# user, a serving container, the bootstrap path inside the image. The image holds agentmesh-server only; the root CA
# tool (agentmesh-deploy ca init|sign) is built on the host (ADR 0030 Decision 7).
# Not part of make verify (make docker-smoke).
# Containers are named, removed first and removed again by the trap, so a killed run leaves at most those three.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NAME="${DOCKER_SMOKE_NAME:-agentmesh-smoke}"
IMAGE="agentmesh-server:smoke"
command -v go >/dev/null || { echo "docker-smoke: FAIL: go is not installed: the root tool, agentmesh-deploy ca, is built on the host because the image holds only agentmesh-server (ADR 0030 Decision 7)" >&2; exit 1; }
# DATA is the serving container's /data, bind-mounted from the host: the CA's files and the database live there, so
# the one-off commands of step 4b and the server see the same store (the files belong to the host user: --user below).
DATA=""
TOOLS=""
cleanup() {
  docker rm -f -v "$NAME" "$NAME-nocfg" "$NAME-nolisten" >/dev/null 2>&1 || true
  if [ -n "$DATA" ]; then rm -rf "$DATA"; fi
  if [ -n "$TOOLS" ]; then rm -rf "$TOOLS"; fi
}
trap cleanup EXIT
cleanup
DATA="$(mktemp -d "${TMPDIR:-/tmp}/agentmesh-smoke.XXXXXX")"
TOOLS="$(mktemp -d "${TMPDIR:-/tmp}/agentmesh-smoke-tools.XXXXXX")"

fail() { echo "docker-smoke: FAIL: $*" >&2; exit 1; }

# expect_exit NAME CODE TEXT ARGS...: run detached (no --rm: an exited --rm container cannot be inspected), wait up to
# 10 s for it to exit, then check the exit code and that its log contains TEXT.
expect_exit() {
  local name="$1" code="$2" text="$3"
  shift 3
  docker run -d --name "$name" "$@" >/dev/null
  local status=""
  for _ in $(seq 1 10); do
    sleep 1
    status="$(docker inspect --format '{{.State.Status}}' "$name")"
    if [ "$status" = exited ]; then break; fi
  done
  if [ "$status" != exited ]; then
    docker rm -f -v "$name" >/dev/null 2>&1 || true
    fail "$name did not exit within 10 s"
  fi
  local got logs
  got="$(docker inspect --format '{{.State.ExitCode}}' "$name")"
  logs="$(docker logs "$name" 2>&1)"
  docker rm -f -v "$name" >/dev/null
  [ "$got" = "$code" ] || fail "$name exited $got, want $code; log: $logs"
  case "$logs" in
    *"$text"*) ;;
    *) fail "$name log lacks \"$text\"; log: $logs" ;;
  esac
  case "$logs" in
    *'://none'*) fail "$name log quotes the key URI; log: $logs" ;;
  esac
}

echo "step 1: docker build"
docker build -q -t "$IMAGE" --build-arg VERSION=smoke "$ROOT" >/dev/null
(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -o "$TOOLS/agentmesh-deploy" ./cmd/agentmesh-deploy)

echo "step 2: no configuration exits 2"
expect_exit "$NAME-nocfg" 2 'exactly one of sqlite or postgres is required' "$IMAGE"
echo "step 2b: a store without listen exits 2"
expect_exit "$NAME-nolisten" 2 'listen is required' -e AGENTMESH_SERVER_SQLITE=/data/agentmesh.db "$IMAGE"
echo "step 2c: the word server is refused"
expect_exit "$NAME-nocfg" 2 'unexpected argument "server"' "$IMAGE" server -listen 0.0.0.0:8420

echo "step 3: version"
got="$(docker run --rm --entrypoint /agentmesh-server "$IMAGE" version)"
[ "$got" = smoke ] || fail "version printed \"$got\", want smoke"
echo "step 3b: the image does not hold the client binary"
if docker run --rm --entrypoint /agentmesh "$IMAGE" version >/dev/null 2>&1; then fail "the image still holds the client binary"; fi

echo "step 4: non-root user"
got="$(docker inspect --format '{{.Config.User}}' "$IMAGE")"
[ "$got" = nonroot ] || fail "image user is \"$got\", want nonroot"

echo "step 4b: the server's CA, the root tool from the host build"
# The four commands of the CA bootstrap: the root tool, the request, the signature, the installation
# (ADR 0019 section 7). The two server commands run once in a throwaway container on the bind mount; the root tool
# runs on the host (the TOOLS build) over the same files; the redirect is on the host.
CA_SETS=(-set root_certificate_file=/data/ca/root.pem -set intermediate_key_file=/data/intermediate.key
  -set installation_name=smoke-installation)
server_run() { docker run --rm --user "$(id -u):$(id -g)" -v "$DATA:/data" --entrypoint /agentmesh-server "$IMAGE" "$@"; }
"$TOOLS/agentmesh-deploy" ca init -dir "$DATA/ca" >/dev/null || fail "ca init failed"
server_run admin -sqlite /data/agentmesh.db "${CA_SETS[@]}" ca csr -out /data/intermediate.csr >/dev/null ||
  fail "ca csr failed"
"$TOOLS/agentmesh-deploy" ca sign -dir "$DATA/ca" "$DATA/intermediate.csr" >"$DATA/intermediate.pem" || fail "ca sign failed"
server_run admin -sqlite /data/agentmesh.db "${CA_SETS[@]}" ca install /data/intermediate.pem >/dev/null ||
  fail "ca install failed"

echo "step 4c: every key provider backend is in the image"
# The image carries all four backends (BUILD_TAGS in the Dockerfile; open note signing-keys 1); an untagged binary
# answers every scheme with "not in this build". With the placeholder URI "<scheme>://none" the three URI-checking
# backends refuse it as a configuration error (exit 2); hashivault does too, because New checks its environment
# (VAULT_ADDR, VAULT_TOKEN), which the container leaves unset. The start checks the root first, so the container
# mounts the CA of step 4b. No key service is needed. The log must carry the
# backend's own text; expect_exit also fails when the log quotes the URI ("://none").
for spec in awskms:2:'agentmesh-server: awskms:' gcpkms:2:'agentmesh-server: gcpkms:' azurekms:2:'agentmesh-server: azurekms:' \
  hashivault:2:'agentmesh-server: hashivault:'; do
  scheme="${spec%%:*}"
  rest="${spec#*:}"
  want="${rest%%:*}"
  text="${rest#*:}"
  expect_exit "$NAME-nolisten" "$want" "$text" --user "$(id -u):$(id -g)" -v "$DATA:/data" \
    -e AGENTMESH_SERVER_LISTEN=0.0.0.0:8420 -e AGENTMESH_SERVER_SQLITE=/data/agentmesh.db \
    -e AGENTMESH_SERVER_ROOT_CERTIFICATE_FILE=/data/ca/root.pem -e AGENTMESH_SERVER_INSTALLATION_NAME=smoke-installation \
    -e "AGENTMESH_SERVER_INTERMEDIATE_KEY_URI=$scheme://none" "$IMAGE"
done

echo "step 5: serving container (read-only root filesystem: docs/ops/deploy.md, Kubernetes)"
docker run -d --name "$NAME" --read-only -p 127.0.0.1::8420 --user "$(id -u):$(id -g)" -v "$DATA:/data" \
  -e AGENTMESH_SERVER_LISTEN=0.0.0.0:8420 -e AGENTMESH_SERVER_SQLITE=/data/agentmesh.db \
  -e AGENTMESH_SERVER_ROOT_CERTIFICATE_FILE=/data/ca/root.pem \
  -e AGENTMESH_SERVER_INTERMEDIATE_KEY_FILE=/data/intermediate.key \
  -e AGENTMESH_SERVER_INSTALLATION_NAME=smoke-installation \
  "$IMAGE" -registration open >/dev/null
port="$(docker port "$NAME" 8420/tcp | head -n 1 | sed 's/.*://')"
[ -n "$port" ] || fail "no published port for $NAME"
body=""
for _ in $(seq 1 20); do
  if body="$(curl -fsS "http://127.0.0.1:$port/v1/discover" 2>/dev/null)"; then break; fi
  body=""
  sleep 1
done
[ -n "$body" ] || fail "/v1/discover did not answer within 20 s; log: $(docker logs "$NAME" 2>&1)"
case "$body" in
  *'"long_poll"'*) ;;
  *) fail "/v1/discover lacks \"long_poll\": $body" ;;
esac

echo "step 5b: GET /v1/health answers the probe tier"
hbody="$(curl -fsS "http://127.0.0.1:$port/v1/health")" || fail "/v1/health did not answer 200; log: $(docker logs "$NAME" 2>&1)"
case "$hbody" in
  *'"tier":"probe"'*) ;;
  *) fail "/v1/health lacks \"tier\":\"probe\": $hbody" ;;
esac
case "$hbody" in
  *'"status":"ok"'*) ;;
  *) fail "/v1/health lacks \"status\":\"ok\": $hbody" ;;
esac

echo "step 5c: a rejected bearer on /v1/health is a 401"
code="$(curl -sS -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer bad' "http://127.0.0.1:$port/v1/health")"
[ "$code" = 401 ] || fail "/v1/health with a bad bearer: want 401, got $code"

echo "step 6: register with an empty body is a 400 problem"
hdr="$(curl -sS -o /dev/null -D - -X POST "http://127.0.0.1:$port/v1/auth/register" | tr -d '\r')"
case "$hdr" in
  "HTTP/"*" 400"*) ;;
  *) fail "register with an empty body: want 400, got: $hdr" ;;
esac
case "$(printf '%s' "$hdr" | tr '[:upper:]' '[:lower:]')" in
  *'content-type: application/problem+json'*) ;;
  *) fail "register with an empty body: not problem+json: $hdr" ;;
esac

echo "step 7: bootstrap inside the image"
got="$(docker exec "$NAME" /agentmesh-server admin -sqlite /data/agentmesh.db create-identity pat 2>&1)"
case "$got" in *'pat created'*) ;; *) fail "create-identity printed: $got" ;; esac
got="$(docker exec "$NAME" /agentmesh-server admin -sqlite /data/agentmesh.db admins add -identity pat 2>&1)"
case "$got" in *added*) ;; *) fail "admins add printed: $got" ;; esac

echo "step 8: startup log"
logs="$(docker logs "$NAME" 2>&1)"
case "$logs" in
  # the server logs the resolved listener address ([::]:8420 for 0.0.0.0:8420), so match the port and the mode
  *':8420 (sqlite, registration open'*) ;;
  *) fail "log lacks the listening line with 'registration open': $logs" ;;
esac
case "$logs" in *', leaf '*) ;; *) fail "the listening line lacks ', leaf ': $logs" ;; esac
case "$logs" in *'generated signing key'* | *'adopted signing key'*) fail "log has a retired signing key line: $logs" ;; esac

echo "step 8b: SIGTERM drains: health 503 first, discover still 200, exit 0 within the default delay and timeout"
# The default shutdown_delay_seconds is 5 and shutdown_timeout_seconds 20 (docs/ops/configuration.md, "Shutdown").
docker kill --signal TERM "$NAME" >/dev/null
drain_start="$(date +%s)"
hcode=""
for _ in $(seq 1 30); do
  hcode="$(curl -sS -o "$DATA/drain-health.json" -w '%{http_code}' "http://127.0.0.1:$port/v1/health" 2>/dev/null || true)"
  if [ "$hcode" = 503 ]; then break; fi
  sleep 0.1
done
[ "$hcode" = 503 ] || fail "/v1/health after SIGTERM: want 503, got ${hcode:-no answer}; log: $(docker logs "$NAME" 2>&1)"
grep -q '"detail":"shutting down"' "$DATA/drain-health.json" || fail "draining health body: $(cat "$DATA/drain-health.json")"
grep -q '"retryable":true' "$DATA/drain-health.json" || fail "draining health is not retryable: $(cat "$DATA/drain-health.json")"
code="$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/v1/discover" 2>/dev/null || true)"
[ "$code" = 200 ] || fail "/v1/discover during the delay: want 200, got ${code:-no answer}"
status=""
for _ in $(seq 1 40); do
  status="$(docker inspect --format '{{.State.Status}}' "$NAME")"
  if [ "$status" = exited ]; then break; fi
  sleep 1
done
[ "$status" = exited ] || fail "the container did not exit within 40 s of SIGTERM"
got="$(docker inspect --format '{{.State.ExitCode}}' "$NAME")"
[ "$got" = 0 ] || fail "the drained container exited $got, want 0; log: $(docker logs "$NAME" 2>&1)"
elapsed=$(($(date +%s) - drain_start))
[ "$elapsed" -ge 4 ] || fail "the container exited ${elapsed}s after SIGTERM, before the 5 s delay"
[ "$elapsed" -le 25 ] || fail "the drain took ${elapsed}s, more than the default delay plus timeout"

echo "step 9: compose example validates; its .env is neither committed nor in the build context"
git -C "$ROOT" check-ignore -q deploy/.env || fail "deploy/.env is not git-ignored"
grep -qxF '**/.env' "$ROOT/.dockerignore" || fail ".dockerignore does not exclude **/.env"
docker compose -f "$ROOT/deploy/docker-compose.yml" --env-file "$ROOT/deploy/example.env" config >/dev/null

echo "docker-smoke: ok"
