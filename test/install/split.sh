#!/bin/bash
# The per-package install targets (install-cli, install-tray, one per GTK
# file manager) must together install exactly what `make install` does,
# with no file in two packages: packages built from them would otherwise
# conflict or miss files. Runs as any user, into temporary DESTDIRs, with
# stand-in binaries (the contents of bin/ don't matter here).
set -euo pipefail
cd "$(dirname "$0")/../.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
touch "$tmp/bin/fetchmountd" "$tmp/bin/fetchmount"

list() { (cd "$1" && find . ! -type d | sed 's|^\./||' | LC_ALL=C sort); }

make -s install BIN="$tmp/bin" DESTDIR="$tmp/all" PREFIX=/usr
list "$tmp/all" > "$tmp/all.list"
: > "$tmp/parts.list"
for t in cli tray nautilus nemo caja; do
  make -s "install-$t" BIN="$tmp/bin" DESTDIR="$tmp/$t" PREFIX=/usr
  list "$tmp/$t" | tee "$tmp/$t.list" >> "$tmp/parts.list"
  [ -s "$tmp/$t.list" ] || { echo "FAIL: install-$t installs nothing"; exit 1; }
done

dups=$(LC_ALL=C sort "$tmp/parts.list" | uniq -d)
[ -z "$dups" ] || { echo "FAIL: in more than one package:"; echo "$dups"; exit 1; }
if ! diff <(LC_ALL=C sort "$tmp/parts.list") "$tmp/all.list"; then
  echo "FAIL: the per-package targets differ from make install (< parts, > install)"
  exit 1
fi
echo "ok: $(wc -l < "$tmp/all.list") files, split over cli, tray, nautilus, nemo, caja"
