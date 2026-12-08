# syntax=docker/dockerfile:1
# tbsim in a container, for the compose bench (compose/README.md, "The
# disks"). The image exists so that the bench needs no `user_allow_other` in
# the machine's /etc/fuse.conf -- root inside a container may pass
# `allow_other` on its own -- and no Go on the machine either.
#
# Nothing is published. compose builds it locally as `garage-tbsim-fuse:local`,
# and `up.sh` builds it on every run, which is a cached no-op unless tbsim
# changed.
FROM golang:1.27.1-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# Static, so the Alpine below can run it: CGO_ENABLED=0 is allowed here because
# tbsim's SQLite is modernc's, pure Go.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /tbsim ./cmd/tbsim

# ---- the mount ----
# All this adds to Alpine is fusermount3: go-fuse does not set DirectMount, so
# it mounts through the suid helper and the helper has to be here
# (`fuse/mount_linux.go`, `fusermountBinary`).
FROM alpine:3.22

RUN apk add --no-cache fuse3

# Inside the container tbsim runs as root, and root may pass allow_other
# without this. It is here so that nothing depends on which check fusermount3
# applies: a mount of ours is reached by the Garage container, which is another
# user. Nothing on the host is touched -- this is the image's own fuse.conf.
RUN echo user_allow_other >> /etc/fuse.conf

COPY --from=build /tbsim /usr/local/bin/tbsim

# No ENTRYPOINT: compose gives the whole command, so the flags are read where
# the mount they describe is declared.
