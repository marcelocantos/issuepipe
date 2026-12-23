#!/bin/sh
# Start as root only long enough to hand an existing Fly volume (created and
# written by earlier root-run releases) to the unprivileged service user,
# then drop privileges. The process that faces the network never runs as root.
set -eu
DATA_DIR="${DATA_DIR:-/data}"
mkdir -p "$DATA_DIR"
chown -R 10001:10001 "$DATA_DIR"
chmod 700 "$DATA_DIR"
exec setpriv --no-new-privs --reuid=10001 --regid=10001 --clear-groups /issuepipe "$@"
