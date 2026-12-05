#!/bin/bash
# Checks version.sh's mapping, and that rpm sorts the results the way the
# builds were made (where rpm is installed).
set -euo pipefail
cd "$(dirname "$0")"
failed=0
check() {
  local got
  got=$(./version.sh "$1")
  if [ "$got" = "$2" ]; then echo "ok    $1 -> $got"; else echo "FAIL  $1 -> $got, want $2"; failed=1; fi
}
check 0.0.2 0.0.2
check v0.0.2 0.0.2
check 0.0.2-branch-3 '0.0.2~branch.3'
check 0.0.2-rpm-packages-12 '0.0.2~rpm.packages.12'
check 0.0.2-feature/x_y-3 '0.0.2~feature.x_y.3'
check v0.0.1-4-g1a2b3c4 '0.0.1^4.g1a2b3c4'
check v0.0.1-4-g1a2b3c4-dirty '0.0.1^4.g1a2b3c4.dirty'
check 1a2b3c4 '0.0.0~g1a2b3c4'
check 1a2b3c4-dirty '0.0.0~g1a2b3c4.dirty'

# older < newer, as rpm compares versions.
before() {
  if [ "$(rpm --eval "%{lua: print(rpm.vercmp('$1', '$2'))}")" = -1 ]; then
    echo "ok    $1 < $2"
  else
    echo "FAIL  $1 is not older than $2"; failed=1
  fi
}
if command -v rpm > /dev/null; then
  before '0.0.0~g1a2b3c4' 0.0.1
  before '0.0.2~branch.3' 0.0.2
  before '0.0.2~branch.3' '0.0.2~branch.4'
  before 0.0.1 '0.0.1^4.g1a2b3c4'
  before '0.0.1^4.g1a2b3c4' '0.0.2~branch.1'
fi
exit $failed
