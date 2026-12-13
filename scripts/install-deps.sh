#!/bin/bash
# Installs what the given make targets need, from the distribution's
# packages (#35):
#   scripts/install-deps.sh [--yes] [TARGET…]
#   scripts/install-deps.sh --print [TARGET…]
#   make deps [TARGETS="install-cli install-tray"]
# The targets are make's; without any, those for `make build test
# test-tray test-fm`. The packages come from scripts/deps.txt, per
# distribution family (Fedora, Arch, Debian and Ubuntu, from
# /etc/os-release). The script shows what it will install and asks first,
# then runs the package manager with sudo unless it runs as root.
#
# Go must be go.mod's version (its toolchain line if it has one). If the go
# on PATH is older, the distribution's Go is installed if that is new
# enough, and otherwise the release from go.dev goes to /usr/local/go (where
# go.dev's instructions put it), linked from /usr/local/bin.
#
#   --yes     don't ask (CI and VM provisioning)
#   --print   print the packages, the Go version needed and what to
#             install by hand, one per line, and install nothing
# OS_RELEASE names another os-release file (the tests use it).
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
deps=$root/scripts/deps.txt

die() { echo "install-deps: $*" >&2; exit 1; }

yes=false print=false
targets=()
for a in "$@"; do
  case $a in
  --yes) yes=true ;;
  --print) print=true ;;
  -*) die "unknown option $a" ;;
  *) targets+=("$a") ;;
  esac
done
# Without targets: what a contributor needs, which is what a fresh system
# lacks to run `make build test test-tray test-fm` (make included).
[ ${#targets[@]} -gt 0 ] || targets=(build test test-tray test-fm)

# The distribution: its own ID first, then the ones it is like. The family
# is the first of those deps.txt has lists for.
os_release=${OS_RELEASE:-/etc/os-release}
[ -r "$os_release" ] || die "$os_release is missing: can't tell the distribution"
ids=$(. "$os_release" && echo "${ID:-} ${ID_LIKE:-}")
family=
for id in $ids; do
  case $id in
  fedora|arch|debian) family=$id; break ;;
  # Some Ubuntu derivatives name only ubuntu in ID_LIKE.
  ubuntu) family=debian; break ;;
  esac
done
[ -n "$family" ] || die "no package lists for this distribution ($ids): Fedora, Arch, Debian and Ubuntu have them (scripts/deps.txt)"
# The lists are looked up by these IDs in order, so the family must be among
# them: an ID_LIKE of only ubuntu falls back to debian's lists.
case " $ids " in *" $family "*) ;; *) ids="$ids $family" ;; esac

# section TARGET: the section's lines, without comments and blank lines.
section() {
  awk -v want="[$1]" '
    /^\[/ { on = ($0 == want); found = found || on; next }
    on && !/^#/ && NF { print }
    END { exit !found }' "$deps"
}

# lines BODY SUFFIX: the lines of a section's BODY for this distribution,
# keyed ID (SUFFIX empty) or ID-manual, from the first of its IDs that has
# any. Fails if none has.
lines() {
  local body=$1 suffix=$2 id
  for id in $ids; do
    if grep -q "^$id$suffix:" <<< "$body"; then
      sed -n "s/^$id$suffix: *//p" <<< "$body"
      return
    fi
  done
  return 1
}

packages=() manual=() seen=" "
add_target() {
  local t=$1 body r
  case $seen in *" $t "*) return ;; esac
  seen+="$t "
  body=$(section "$t") || die "no target $t in scripts/deps.txt (targets: $(sed -n 's/^\[\(.*\)\]$/\1/p' "$deps" | xargs))"
  for r in $(sed -n 's/^requires: *//p' <<< "$body"); do add_target "$r"; done
  local list m
  list=$(lines "$body" "") ||
    die "$t isn't built on $family (only on: $(sed -n 's/^\([a-z]*\):.*/\1/p' <<< "$body" | grep -vx requires | xargs))"
  # shellcheck disable=SC2206 # package names have no spaces or globs
  packages+=($list)
  while IFS= read -r m; do [ -n "$m" ] && manual+=("$m"); done < <(lines "$body" -manual || true)
}
for t in "${targets[@]}"; do add_target "$t"; done

# @go stands for Go; everything else is a package.
want_go=false
pkgs=()
for p in "${packages[@]}"; do
  if [ "$p" = @go ]; then want_go=true; else pkgs+=("$p"); fi
done
# dedupe: each package once, in the order first named.
dedupe() {
  local uniq=() p
  for p in "${pkgs[@]+"${pkgs[@]}"}"; do
    case " ${uniq[*]} " in *" $p "*) ;; *) uniq+=("$p") ;; esac
  done
  pkgs=("${uniq[@]+"${uniq[@]}"}")
}
dedupe

# Something to install by hand only if its command isn't already there.
todo=()
for m in "${manual[@]+"${manual[@]}"}"; do
  command -v "${m%% *}" > /dev/null || todo+=("${m#* }")
done

go_need=
if $want_go; then
  go_need=$(sed -n 's/^toolchain go//p' "$root/go.mod")
  [ -n "$go_need" ] || go_need=$(sed -n 's/^go //p' "$root/go.mod")
  [ -n "$go_need" ] || die "go.mod names no Go version"
fi

if $print; then
  for p in "${pkgs[@]+"${pkgs[@]}"}"; do echo "package $p"; done
  [ -z "$go_need" ] || echo "go $go_need"
  for m in "${todo[@]+"${todo[@]}"}"; do echo "manual $m"; done
  exit 0
fi

# ver_ge A B: version A is B or newer.
ver_ge() { [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -1)" = "$2" ]; }

# The Go on PATH, as itself: from /, so that no go.mod makes it switch
# toolchains.
go_have() { (cd / && GOTOOLCHAIN=local go env GOVERSION 2> /dev/null | sed 's/^go//') || true; }

go_missing=false
if $want_go; then
  have=$(go_have)
  if [ -z "$have" ] || ! ver_ge "$have" "$go_need"; then
    go_missing=true
    # For go.dev's release, should the distribution's be too old.
    pkgs+=(curl tar gzip)
    [ "$family" != debian ] || pkgs+=(ca-certificates)
  fi
fi

dedupe

sudo=()
if [ "$(id -u)" != 0 ]; then
  command -v sudo > /dev/null || die "needs sudo, or to run as root"
  sudo=(sudo)
fi

case $family in
fedora)
  install=(dnf -y install --setopt=install_weak_deps=False)
  go_pkg=golang
  go_candidate() { "${sudo[@]}" dnf repoquery -q --latest-limit=1 --queryformat '%{version}\n' golang 2> /dev/null | head -1; }
  ;;
arch)
  # Arch supports no partial upgrades: sync and upgrade with the install.
  install=(pacman -Syu --needed --noconfirm)
  go_pkg=go
  go_candidate() { pacman -Si go 2> /dev/null | awk '/^Version/ { print $3; exit }'; }
  ;;
debian)
  install=(env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends)
  go_pkg=golang-go
  # 2:1.24~2 means Go 1.24.
  go_candidate() { apt-cache policy golang-go 2> /dev/null | awk '/Candidate:/ { print $2 }'; }
  ;;
esac

echo "For: ${targets[*]} ($family)"
[ ${#pkgs[@]} = 0 ] || echo "Packages: ${pkgs[*]}"
if $go_missing; then
  echo "Go $go_need, for go.mod (the go on PATH is ${have:-missing}): the distribution's $go_pkg if it is new enough, else go.dev's release into /usr/local/go$([ ! -e /usr/local/go ] || echo ', replacing the one there')"
fi
[ "$family" != arch ] || echo "pacman upgrades the whole system with them: Arch supports no partial upgrades."
[ ${#sudo[@]} = 0 ] || echo "This runs the package manager with sudo."
if [ ${#pkgs[@]} = 0 ] && ! $go_missing; then
  echo "Nothing to install."
else
  if ! $yes; then
    [ -t 0 ] || die "not asking without a terminal: run with --yes"
    read -r -p "Install? [y/N] " answer
    case $answer in y|Y|yes) ;; *) echo "Nothing installed."; exit 1 ;; esac
  fi

  if [ ${#pkgs[@]} -gt 0 ]; then
    [ "$family" != debian ] || "${sudo[@]}" apt-get update -q
    "${sudo[@]}" "${install[@]}" "${pkgs[@]}"
  fi

  if $go_missing; then
    candidate=$(go_candidate | sed 's/^[0-9]*://; s/[-~+].*//')
    if [ -n "$candidate" ] && ver_ge "$candidate" "$go_need"; then
      echo "Go: $go_pkg $candidate"
      "${sudo[@]}" "${install[@]}" "$go_pkg"
    else
      echo "Go: the distribution's is ${candidate:-missing}, older than $go_need: go.dev's release into /usr/local/go$([ ! -e /usr/local/go ] || echo ', replacing the one there')"
      case $(uname -m) in
      x86_64) arch=amd64 ;;
      aarch64) arch=arm64 ;;
      *) die "no Go release for $(uname -m) here: install Go $go_need by hand" ;;
      esac
      tarball=go$go_need.linux-$arch.tar.gz
      tmp=$(mktemp -d)
      trap 'rm -rf "$tmp"' EXIT
      curl -fsSL -o "$tmp/$tarball" "https://dl.google.com/go/$tarball"
      sum=$(curl -fsSL "https://dl.google.com/go/$tarball.sha256")
      echo "$sum  $tmp/$tarball" | sha256sum -c --quiet - || die "$tarball doesn't match its checksum"
      "${sudo[@]}" rm -rf /usr/local/go
      "${sudo[@]}" tar -C /usr/local -xzf "$tmp/$tarball"
      "${sudo[@]}" ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
    fi
    hash -r
    have=$(go_have)
    if [ -z "$have" ] || ! ver_ge "$have" "$go_need"; then
      echo "install-deps: Go $go_need is installed, but the go on PATH ($(command -v go || echo none)) is ${have:-missing}: put /usr/local/bin first in PATH" >&2
      exit 1
    fi
  fi
fi

if [ ${#todo[@]} -gt 0 ]; then
  echo
  echo "Install these by hand; no $family package provides them:"
  printf '  %s\n' "${todo[@]}"
fi
