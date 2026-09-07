# Build and run on the same base so the CGO binary's glibc matches.
# Ubuntu 24.04: g++ ≥13 with C++23 <format> (required by sqlpipe).
#
# The base is pinned by digest, not by the mutable `24.04` tag, so a rebuild
# cannot silently land on a different image than the one that was reviewed.
# Refresh with: docker buildx imagetools inspect ubuntu:24.04
#
# Go toolchain, with the checksum published alongside it at
# https://go.dev/dl/?mode=json&include=all — the tarball is verified before it
# is unpacked, so a compromised mirror or a MITM cannot seed the build.
ARG GO_VERSION=1.25.7
ARG GO_SHA256=12e6d6a191091ae27dc31f6efc630e3a3b8ba409baf3573d955b196fdf086005

FROM ubuntu:24.04@sha256:33ceb71981b602c1a7443a53469e4dba065f7503eab3078a2d7a57a2ab987517 AS build
WORKDIR /src

ARG GO_VERSION
ARG GO_SHA256
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl g++ make \
 && rm -rf /var/lib/apt/lists/* \
 && curl -fsSL -o /tmp/go.tar.gz "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" \
 && echo "${GO_SHA256}  /tmp/go.tar.gz" | sha256sum -c - \
 && tar -C /usr/local -xzf /tmp/go.tar.gz \
 && rm /tmp/go.tar.gz
ENV PATH=/usr/local/go/bin:$PATH

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=1 go build -o /issuepipe ./cmd/issuepipe

FROM ubuntu:24.04@sha256:33ceb71981b602c1a7443a53469e4dba065f7503eab3078a2d7a57a2ab987517

# Fixed ids so the Fly volume's ownership survives an image rebuild.
ARG APP_USER=issuepipe
ARG APP_UID=10001
ARG APP_GID=10001

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates libstdc++6 \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid "${APP_GID}" "${APP_USER}" \
 && useradd --uid "${APP_UID}" --gid "${APP_GID}" --home-dir /data \
    --no-create-home --shell /usr/sbin/nologin "${APP_USER}" \
 && mkdir -p /data \
 && chown "${APP_UID}:${APP_GID}" /data
COPY --from=build /issuepipe /issuepipe
EXPOSE 8080
ENV LISTEN_ADDR=:8080 DATA_DIR=/data

# The service is internet-facing and holds a GitHub token, so it must not run
# as uid 0. Port 8080 is unprivileged, so nothing here needs root.
USER issuepipe:issuepipe
CMD ["/issuepipe"]
