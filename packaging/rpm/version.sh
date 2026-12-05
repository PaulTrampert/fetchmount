#!/bin/bash
# Maps the build's VERSION (the Makefile's) to an rpm Version, which can't
# contain "-" and has to sort the way the builds were made:
#
#   0.0.2                  0.0.2               a release (#31's version step)
#   0.0.2-branch-3         0.0.2~branch.3      a branch build: "~" sorts before
#                                              0.0.2, as the pre-release it is
#   v0.0.1-4-g1a2b3c4      0.0.1^4.g1a2b3c4    `git describe` after a tag: "^"
#                                              sorts after 0.0.1
#   1a2b3c4[-dirty]        0.0.0~g1a2b3c4[.dirty]   `git describe --always`
#                                              with no tag yet
#
# Characters rpm doesn't allow in a version (a branch's "/", say) become ".".
#   version.sh VERSION
set -euo pipefail
v=${1#v}
semver='[0-9]+\.[0-9]+\.[0-9]+'
if ! [[ $v =~ ^$semver ]]; then
  v=0.0.0-g$v
fi
if [[ $v =~ ^($semver)-([0-9]+-g[0-9a-f]+(-dirty)?)$ ]]; then
  base=${BASH_REMATCH[1]} sep='^' rest=${BASH_REMATCH[2]}
elif [[ $v =~ ^($semver)-(.+)$ ]]; then
  base=${BASH_REMATCH[1]} sep='~' rest=${BASH_REMATCH[2]}
elif [[ $v =~ ^$semver$ ]]; then
  echo "$v"
  exit 0
else
  echo "version.sh: can't map version '$1'" >&2
  exit 1
fi
rest=$(printf %s "$rest" | tr -c 'A-Za-z0-9._+' '.')
echo "$base$sep$rest"
