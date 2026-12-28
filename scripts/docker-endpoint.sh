#!/usr/bin/env bash
# Sourced by scripts/dev-db.sh, scripts/dev-up.sh, scripts/dev-down.sh,
# scripts/dev-up-smoke.sh, scripts/cats-gate.sh, scripts/unit-linux.sh
# and the image target of the Makefile; running it does nothing.
#
# pin_docker_endpoint: resolves the Docker endpoint (DOCKER_HOST, else the
# active context's endpoint), refuses anything that is not a local unix socket,
# and pins it: DOCKER_HOST is exported with that endpoint and DOCKER_CONTEXT is
# unset, so every later docker call reaches the same daemon. Call it before
# any other docker call and before any key is read. It also pins the image
# builder: BUILDX_BUILDER is set to default (the builder bound to the pinned
# DOCKER_HOST) and BUILDKIT_HOST, COMPOSE_ENV_FILES, COMPOSE_PROFILES,
# COMPOSE_PROJECT_DIRECTORY and COMPOSE_PATH_SEPARATOR are unset, so no
# inherited setting can send a build to another engine or alter compose file
# inputs, paths or active profiles. Prints the reason and returns 1 when it
# refuses.
# safe_context NAME: NAME if it matches ^[A-Za-z0-9._-]{1,64}$, else "(unnamed)".
safe_context() {
	if [[ $1 =~ ^[A-Za-z0-9._-]{1,64}$ ]]; then echo "$1"; else echo "(unnamed)"; fi
}

pin_docker_endpoint() {
	local context endpoint source
	if [[ -n ${DOCKER_HOST:-} ]]; then
		endpoint=$DOCKER_HOST
		source=DOCKER_HOST
	else
		context=$(docker context show 2>/dev/null) || {
			echo "docker context show failed; is Docker installed?" >&2
			return 1
		}
		source="the active context $(safe_context "$context")"
		endpoint=$(docker context inspect "$context" --format '{{.Endpoints.docker.Host}}' 2>/dev/null) || {
			echo "docker context inspect failed for $source" >&2
			return 1
		}
	fi
	if [[ $endpoint != unix://* ]]; then
		# The endpoint is never printed (any part of it may hold a credential):
		# only its scheme, when that is a plain scheme name, and its source.
		local scheme=unknown
		if [[ $endpoint == *://* && ${endpoint%%://*} =~ ^[a-z][a-z0-9+.-]*$ ]]; then
			scheme=${endpoint%%://*}
		fi
		echo "the Docker endpoint from $source (scheme $scheme) is not a local unix socket; only local Docker is used" >&2
		return 1
	fi
	export DOCKER_HOST=$endpoint
	export BUILDX_BUILDER=default
	unset DOCKER_CONTEXT BUILDKIT_HOST COMPOSE_ENV_FILES COMPOSE_PROFILES COMPOSE_PROJECT_DIRECTORY COMPOSE_PATH_SEPARATOR
}
