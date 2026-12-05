#!/bin/bash
# The uninstall targets must remove everything the matching install
# targets put in place, and nothing else: whole (`install` then
# `uninstall`), per package (install-X then uninstall-X), and one package
# out of a full install, which must leave the others intact. Their file
# lists are written out by hand in the Makefile, so this is what catches
# them drifting from the install targets. Runs as any user, into
# temporary DESTDIRs, with stand-in binaries.
set -euo pipefail
cd "$(dirname "$0")/../.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
touch "$tmp/bin/fetchmountd" "$tmp/bin/fetchmount"
parts="cli tray nautilus nemo caja"

list() { (cd "$1" && find . ! -type d | sed 's|^\./||' | LC_ALL=C sort); }
# Files, and directories named after fetchmount: everything an uninstall
# must take out. Shared directories (bin, share/applications, ...) stay.
leftovers() { (cd "$1" && find . \( ! -type d -o -name '*fetchmount*' \) | sed 's|^\./||' | LC_ALL=C sort); }
expect_empty() { # dir, what
  local left
  left=$(leftovers "$1")
  [ -z "$left" ] || { echo "FAIL: $2 leaves:"; echo "$left"; exit 1; }
}

# Whole, for the layout the VMs use and for the default one.
for layout in "/usr /etc" "/usr/local /usr/local/etc"; do
  read -r prefix sysconfdir <<< "$layout"
  vars=(BIN="$tmp/bin" DESTDIR="$tmp/all" PREFIX="$prefix" SYSCONFDIR="$sysconfdir")
  rm -rf "$tmp/all"
  make -s install "${vars[@]}"
  # Bytecode Python may write next to the tray's modules.
  mkdir -p "$tmp/all$prefix/share/fetchmount/tray/fetchmount_tray/__pycache__"
  touch "$tmp/all$prefix/share/fetchmount/tray/fetchmount_tray/__pycache__/app.cpython-313.pyc"
  make -s uninstall "${vars[@]}"
  expect_empty "$tmp/all" "make install then make uninstall (PREFIX=$prefix)"
done

# Per package, and each package out of a full install.
rm -rf "$tmp/all"
make -s install BIN="$tmp/bin" DESTDIR="$tmp/all" PREFIX=/usr
list "$tmp/all" > "$tmp/all.list"
for t in $parts; do
  make -s "install-$t" BIN="$tmp/bin" DESTDIR="$tmp/$t" PREFIX=/usr
  list "$tmp/$t" > "$tmp/$t.list"
  make -s "uninstall-$t" BIN="$tmp/bin" DESTDIR="$tmp/$t" PREFIX=/usr
  expect_empty "$tmp/$t" "install-$t then uninstall-$t"

  rm -rf "$tmp/rest"
  cp -a "$tmp/all" "$tmp/rest"
  make -s "uninstall-$t" BIN="$tmp/bin" DESTDIR="$tmp/rest" PREFIX=/usr
  if ! diff <(LC_ALL=C comm -23 "$tmp/all.list" "$tmp/$t.list") <(list "$tmp/rest"); then
    echo "FAIL: uninstall-$t out of a full install (< expected, > left)"
    exit 1
  fi
done

# Dolphin, against a fabricated manifest: building the plugins needs KF6
# and extra-cmake-modules. cmake --install writes the paths without
# DESTDIR.
plugdir=usr/lib64/qt6/plugins/kf6
printf '/%s\n' "$plugdir/overlayicon/fetchmountoverlay.so" "$plugdir/kfileitemaction/fetchmountactions.so" > "$tmp/manifest"
mkdir -p "$tmp/dolphin/$plugdir/overlayicon" "$tmp/dolphin/$plugdir/kfileitemaction"
while read -r p; do touch "$tmp/dolphin$p"; done < "$tmp/manifest"
touch "$tmp/dolphin/$plugdir/overlayicon/other.so"
if make -s uninstall-dolphin DESTDIR="$tmp/dolphin" DOLPHIN_MANIFEST="$tmp/missing" >/dev/null 2>&1; then
  echo "FAIL: uninstall-dolphin succeeds without a manifest"
  exit 1
fi
make -s uninstall-dolphin DESTDIR="$tmp/dolphin" DOLPHIN_MANIFEST="$tmp/manifest"
if [ "$(list "$tmp/dolphin")" != "$plugdir/overlayicon/other.so" ]; then
  echo "FAIL: uninstall-dolphin leaves the wrong files:"
  list "$tmp/dolphin"
  exit 1
fi

echo "ok: uninstall, uninstall-{${parts// /,}} and uninstall-dolphin remove what install put in place"
