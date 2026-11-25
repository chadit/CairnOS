# CairnOS container image: multi-stage, static binary, alpine runtime,
# non-root, exec-form entrypoint and health check.

# The builder runs the Go release go.mod's go line names, pinned by digest.
# scripts/update-deps.sh moves the tag with the go line, and the digest to the
# one Docker Hub pushed for that tag at least three days before.
FROM golang:1.27.2-alpine@sha256:f92b6ef800e499660581efdabdf25d9d817a9d124eaf900924f0504e7e27e12d AS builder

WORKDIR /src

# Dependency download sits in its own layer so source edits do not refetch
# modules.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO_ENABLED=0 keeps the binary static, so it needs no C library from the
# runtime stage. The timetzdata tag builds Go's time zone database into it:
# alpine ships none, and a schedule may name a zone with CRON_TZ=. The image
# ships third-party code, and MIT, BSD, and Apache-2.0 require their license and
# NOTICE texts to travel with it, so they are generated from the versions go.mod
# pins for the platform this stage builds.
RUN CGO_ENABLED=0 go build -tags timetzdata -o /out/cairnos ./cmd/cairnos \
    && sh scripts/third-party-notices.sh > /out/THIRD_PARTY_NOTICES.txt

# One alpine release, pinned by digest, for its root certificates and its
# writable /tmp. scripts/update-deps.sh moves it to the newest alpine X.Y.Z
# release Docker Hub pushed at least three days before.
FROM alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

COPY --from=builder /out/cairnos /usr/local/bin/cairnos
COPY --from=builder /src/LICENSE /out/THIRD_PARTY_NOTICES.txt /usr/share/doc/cairnos/

# The account the process runs as, nonroot with uid and gid 65532 and a
# writable home, which alpine lacks and distroless had: without it HOME is / and
# Go's user and group lookups fail. busybox makes it, with no package install.
# /data belongs to that account because a new volume takes the owner of the
# folder the image has at its mount point, and with no folder there Docker
# leaves the volume owned by root.
RUN addgroup -g 65532 nonroot \
    && adduser -D -u 65532 -G nonroot -h /home/nonroot -s /sbin/nologin nonroot \
    && install -d -o 65532 -g 65532 /data

USER 65532:65532

# 7777 serves gRPC, 8080 the HTTP API, and 9090 Prometheus metrics.
EXPOSE 7777 8080 9090

VOLUME ["/data"]

HEALTHCHECK CMD ["/usr/local/bin/cairnos", "health", "--dir", "/data"]

ENTRYPOINT ["/usr/local/bin/cairnos"]

# The API server is the long-lived process; the scheduler daemon runs inside
# serve.
CMD ["serve", "--dir", "/data"]
