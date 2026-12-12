# The agentmesh-server image: a build stage on the official Go image and a
# final stage on distroless static (no shell, no package manager, CA roots in
# /etc/ssl/certs/ca-certificates.crt for ssl=true with no wallet on Oracle),
# running as the non-root user 65532 unless the compose file says another.
#
# Both base images are pinned by digest (the index digest, so every
# architecture resolves); the tag is recorded beside each. A newer digest is a
# deliberate change: resolve it with `docker buildx imagetools inspect <tag>`.
#
# The binary is built with no build tags, so no test seam is linked (a test in
# cmd/agentmesh-server fails if one is), static (CGO_ENABLED=0), for Linux.
# Build from the repository root: docker build -f deploy/Dockerfile .
# The context excludes .local/ and .git/ (.dockerignore): no key or
# certificate enters the image.

# golang:1.27
FROM golang:1.27@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH
# The version `agentmesh-server version` prints: --build-arg VERSION=<v>
# (default dev, the value main.go declares). It is data in the -X flag, never
# shell text: a value with spaces or quotes is refused by the build.
ARG VERSION=dev
RUN case "$VERSION" in ""|*[!A-Za-z0-9._+-]*) echo "VERSION must be non-empty and hold only letters, digits and . _ + -" >&2; exit 1;; esac && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=${TARGETARCH:-$(go env GOARCH)} \
    go build -trimpath -ldflags "-X main.version=${VERSION}" -o /out/agentmesh-server ./cmd/agentmesh-server

# gcr.io/distroless/static-debian13:nonroot
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/agentmesh-server /usr/local/bin/agentmesh-server
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/agentmesh-server"]
