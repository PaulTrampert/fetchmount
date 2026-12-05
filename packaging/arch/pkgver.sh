#!/bin/bash
# Maps the build's VERSION to an Arch pkgver. A pkgver can't contain `-`,
# `:` or `/`, and pacman has to order the results the way the versions go:
#
#   VERSION                 from                pkgver
#   0.0.2                   release             0.0.2
#   0.0.2-arch-packages-3   branch build        0.0.2pre.arch.packages.3   older than 0.0.2
#   v0.0.1-3-gabc1234       git describe        0.0.1.3.gabc1234           newer than 0.0.1
#   7aa5ce0[-dirty]         no tags yet         0.0.0.g7aa5ce0[.dirty]
#
# A branch build's version is the next release's number with a suffix, so
# it has to sort before that release. pacman sorts a letter run glued to a
# number before the bare number (0.0.2pre < 0.0.2) but one after a dot
# after it (0.0.2.x > 0.0.2), hence `pre`. Anything else outside
# [A-Za-z0-9._] becomes a dot.
#   pkgver.sh VERSION | pkgver.sh --test
set -euo pipefail

map() {
  local v=${1#v} base rest
  if [[ $v =~ ^([0-9]+\.[0-9]+\.[0-9]+)(-(.*))?$ ]]; then
    base=${BASH_REMATCH[1]} rest=${BASH_REMATCH[3]}
    if [ -z "$rest" ]; then
      v=$base
    elif [[ $rest =~ ^[0-9]+-g[0-9a-f]+(-dirty)?$ ]]; then
      v=$base.$rest
    else
      v=${base}pre.$rest
    fi
  else
    v=0.0.0.g$v
  fi
  sed -E 's/[^A-Za-z0-9._]+/./g; s/\.+$//' <<<"$v"
}

if [ "${1:-}" = --test ]; then
  fail=0
  while read -r in want; do
    got=$(map "$in")
    if [ "$got" != "$want" ]; then
      echo "FAIL: $in -> $got, want $want"
      fail=1
    fi
  done <<'EOF'
0.0.2 0.0.2
v0.0.2 0.0.2
0.0.2-arch-packages-3 0.0.2pre.arch.packages.3
0.0.2-feature/x-1 0.0.2pre.feature.x.1
0.0.2-123-fix-1 0.0.2pre.123.fix.1
v0.0.1-3-gabc1234 0.0.1.3.gabc1234
v0.0.1-3-gabc1234-dirty 0.0.1.3.gabc1234.dirty
7aa5ce0 0.0.0.g7aa5ce0
7aa5ce0-dirty 0.0.0.g7aa5ce0.dirty
EOF
  # The order pacman has to see (where pacman is installed).
  if command -v vercmp >/dev/null; then
    while read -r older newer; do
      [ "$(vercmp "$older" "$newer")" = -1 ] || { echo "FAIL: pacman doesn't sort $older before $newer"; fail=1; }
    done <<'EOF'
0.0.1 0.0.2pre.arch.packages.3
0.0.2pre.arch.packages.3 0.0.2
0.0.2pre.123.fix.1 0.0.2
0.0.2pre.arch.packages.3 0.0.2pre.arch.packages.4
0.0.1 0.0.1.3.gabc1234
0.0.1.3.gabc1234 0.0.2pre.arch.packages.3
0.0.0.g7aa5ce0 0.0.1
EOF
  fi
  [ $fail = 0 ] && echo "ok: pkgver mapping"
  exit $fail
fi

[ $# = 1 ] && [ -n "$1" ] || { echo "usage: $0 VERSION | --test" >&2; exit 2; }
map "$1"
