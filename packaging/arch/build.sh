#!/bin/bash
# Builds the Arch packages from this checkout and a pacman repository of
# them (#26): `make arch-repo [VERSION=0.0.2]`. Runs on Arch, as a user
# other than root (makepkg refuses root), with the PKGBUILD's makedepends
# installed. The result, in dist/arch/repo, is what a GitHub release
# carries: the packages, and fetchmount.db and fetchmount.files as real
# files, because release assets can't be symlinks.
#   build.sh VERSION
set -euo pipefail
cd "$(dirname "$0")/../.."
[ $# = 1 ] && [ -n "$1" ] || { echo "usage: $0 VERSION" >&2; exit 2; }

pkgver=$(packaging/arch/pkgver.sh "$1")
work=$PWD/dist/arch/build
repo=$PWD/dist/arch/repo
rm -rf "$work" "$repo"
mkdir -p "$work" "$repo"

# The source is the checkout as it is: tracked files with their local
# changes, and new files git doesn't ignore.
git ls-files -z --cached --others --exclude-standard |
  while IFS= read -r -d '' f; do [ -e "$f" ] && printf '%s\0' "$f"; done |
  tar --null -T - --transform "s|^|fetchmount-$pkgver/|" -czf "$work/fetchmount-$pkgver.tar.gz"
# VERSION as it is goes to _fmversion: shell-quoted for the PKGBUILD, then
# escaped for sed's replacement.
fmversion=$(printf %q "$1")
fmversion=${fmversion//\\/\\\\}
fmversion=${fmversion//&/\\&}
fmversion=${fmversion//|/\\|}
# The commit is a hex hash: no quoting needed.
fmcommit=$(git rev-parse --short HEAD)
sed -e "s/^pkgver=.*/pkgver=$pkgver/" -e "s|^_fmversion=.*|_fmversion=$fmversion|" \
  -e "s|^_fmcommit=.*|_fmcommit=$fmcommit|" \
  packaging/arch/PKGBUILD > "$work/PKGBUILD"

(cd "$work" && PKGDEST="$repo" PKGEXT=.pkg.tar.zst makepkg -f --noconfirm)

cd "$repo"
repo-add -q fetchmount.db.tar.gz ./*.pkg.tar.zst
for db in fetchmount.db fetchmount.files; do
  rm -f "$db" "$db.tar.gz.old"
  mv "$db.tar.gz" "$db"
done
ls -l
