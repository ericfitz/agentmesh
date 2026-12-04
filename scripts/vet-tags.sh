#!/usr/bin/env bash
# go vet and go build for every external key provider build tag, each alone and
# all four together, for linux only: the server runs on Linux only, so nothing of
# it builds for Windows (ADR 0030 addendum of 2026-12-04; signing-keys plan, Task 9). The
# adapter packages carry no tag, so the default gates already compile them; the
# tags add the registering files in internal/server/cmd and the SDKs they link
# (the build goes through ./cmd/agentmesh-server).
#   usage: vet-tags.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

all=awskms,gcpkms,azurekms,hashivault
sets=(awskms gcpkms azurekms hashivault "$all")
for tags in "${sets[@]}"; do
	echo "vet-tags: GOOS=linux -tags $tags"
	GOOS=linux CGO_ENABLED=0 go vet -tags "$tags" ./...
	GOOS=linux CGO_ENABLED=0 go build -tags "$tags" -o /dev/null ./cmd/agentmesh-server
done
echo "vet-tags: ok"
