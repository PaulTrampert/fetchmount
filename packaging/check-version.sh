#!/bin/bash
# Checks that fetchmount and fetchmountd in DIR were built as VERSION (#47):
# `--version` prints exactly that. CI runs it on the binaries make built
# and on the ones each package installed.
#   VERSION=0.0.2 check-version.sh DIR
set -euo pipefail
: "${VERSION:?VERSION is unset}"
[ $# = 1 ] || { echo "usage: VERSION=... $0 DIR" >&2; exit 2; }
status=0
for prog in fetchmount fetchmountd; do
  got=$("$1/$prog" --version)
  if [ "$got" = "$VERSION" ]; then
    echo "$1/$prog --version: $got"
  else
    echo "$1/$prog --version says '$got', not '$VERSION'" >&2
    status=1
  fi
done
exit $status
