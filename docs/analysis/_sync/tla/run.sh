#!/bin/sh
# Run every TLC configuration for IssueSync; output to tlc-<cfg>.out.
# Usage: TLA2TOOLS=/path/to/tla2tools.jar ./run.sh
set -u
cd "$(dirname "$0")"
for cfg in *.cfg; do
  name=${cfg%.cfg}
  nice java -XX:+UseParallelGC -cp "$TLA2TOOLS" tlc2.TLC -workers 2 -deadlock \
    -metadir "${TMPDIR:-/tmp}/issuesync-states-$name" -config "$cfg" IssueSync.tla \
    > "tlc-$name.out" 2>&1
  echo "$name: exit $? — $(grep -E 'violated|No error has been found|Error:' "tlc-$name.out" | head -1)"
done
