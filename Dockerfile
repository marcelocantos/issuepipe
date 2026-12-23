# Build and run on the same base so the CGO binary's glibc matches.
# Ubuntu 24.04: g++ ≥13 with C++23 <format> (required by sqlpipe).
FROM ubuntu:24.04 AS build
WORKDIR /src

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl g++ make \
 && rm -rf /var/lib/apt/lists/* \
 && curl -fsSL https://go.dev/dl/go1.27.4.linux-amd64.tar.gz \
    | tar -C /usr/local -xz
ENV PATH=/usr/local/go/bin:$PATH

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=1 go build -o /issuepipe ./cmd/issuepipe

FROM ubuntu:24.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates libstdc++6 \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /data
COPY --from=build /issuepipe /issuepipe
# The entrypoint chowns the volume to uid 10001, then drops to it (setpriv,
# from util-linux, is in the base image). It cannot be a plain USER: a Fly
# volume made by an earlier root-run release is root-owned.
COPY docker-entrypoint.sh /docker-entrypoint.sh
EXPOSE 8080 8443
ENV LISTEN_ADDR=:8080 DATA_DIR=/data
ENTRYPOINT ["/docker-entrypoint.sh"]
