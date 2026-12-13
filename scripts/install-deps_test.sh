#!/bin/bash
# Checks scripts/deps.txt and how install-deps.sh reads it (#35), with
# stand-in os-release files and --print, so nothing is installed. Whether
# the packages exist and are enough is checked by running the script on
# each distribution (CI's desktop and packaging jobs, the desktop VMs).
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fail=0

os() { printf 'ID=%s\nID_LIKE="%s"\n' "$2" "${3:-}" > "$tmp/$1"; }
os fedora fedora
os arch arch
os endeavouros endeavouros arch
os debian debian
os ubuntu ubuntu debian
os mint linuxmint "ubuntu debian"
os elementary elementary ubuntu
os opensuse opensuse-tumbleweed "opensuse suse"

# deps OS TARGET…: what install-deps.sh would install there.
deps() { local o=$1; shift; OS_RELEASE=$tmp/$o scripts/install-deps.sh --print "$@"; }
has() {
  local what=$1 line=$2; shift 2
  if ! deps "$@" | grep -qxF "$line"; then
    echo "FAIL: $what: no line '$line' for $*"
    fail=1
  fi
}
hasnt() {
  local what=$1 line=$2; shift 2
  if deps "$@" | grep -qxF "$line"; then
    echo "FAIL: $what: line '$line' for $*"
    fail=1
  fi
}
fails() {
  local what=$1; shift
  if deps "$@" > /dev/null 2>&1; then
    echo "FAIL: $what: $* succeeded"
    fail=1
  fi
}

# Every target but the packaging ones is for every distribution.
everywhere=(build vet test test-install test-tray test-fm e2e install-cli install-tray install-tray-gnome
  install-nautilus install-nemo install-caja install-dolphin)
for o in fedora arch endeavouros debian ubuntu mint elementary; do
  for t in "${everywhere[@]}"; do
    deps "$o" "$t" > /dev/null || { echo "FAIL: $t on $o"; fail=1; }
  done
done

# Each section is a make target (install-tray-gnome is part of install-tray).
for t in $(sed -n 's/^\[\(.*\)\]$/\1/p' scripts/deps.txt); do
  [ "$t" = install-tray-gnome ] && continue
  make -n "$t" > /dev/null 2>&1 || { echo "FAIL: [$t] in deps.txt isn't a make target"; fail=1; }
done
# Each target README.md's dependency table names has a section.
for t in $(sed -n '/^| Dependency /,/^$/p' README.md | grep -o '`[a-z-]*`' | tr -d '`' | sort -u); do
  grep -qxF "[$t]" scripts/deps.txt || { echo "FAIL: README.md's $t has no section in deps.txt"; fail=1; }
done

# Go is go.mod's version, for everything that builds Go.
go=$(sed -n 's/^toolchain go//p' go.mod)
[ -n "$go" ] || go=$(sed -n 's/^go //p' go.mod)
for t in build test test-tray test-fm e2e rpm; do has "Go" "go $go" fedora "$t"; done
hasnt "no Go" "go $go" fedora install-tray
# Arch's packaging needs Go as the package (makepkg checks makedepends).
has "Arch's Go" "package go" arch arch-repo
hasnt "Arch's Go" "go $go" arch arch-repo

# requires brings in other targets' packages, each once.
has "test-tray requires install-tray" "package python3-pyside6" fedora test-tray
has "rpm requires install-dolphin" "package kf6-kio-devel" fedora rpm
n=$(deps fedora build test test-tray test-fm install-tray | grep -cx 'package make')
[ "$n" = 1 ] || { echo "FAIL: make listed $n times"; fail=1; }

# Ubuntu (and what is like it) overrides Debian where it lists something.
has "Debian's AppIndicator" "package gnome-shell-extension-appindicator" debian install-tray-gnome
has "Ubuntu's AppIndicator" "package gnome-shell-ubuntu-extensions" ubuntu install-tray-gnome
has "Mint is like Ubuntu" "package gnome-shell-ubuntu-extensions" mint install-tray-gnome
has "ID_LIKE only ubuntu" "package gnome-shell-ubuntu-extensions" elementary install-tray-gnome
has "ID_LIKE only ubuntu falls back to Debian" "package python3-pyside6.qtcore" elementary install-tray
has "Ubuntu falls back to Debian" "package python3-pyside6.qtcore" ubuntu install-tray
has "Arch-likes" "package pyside6" endeavouros install-tray

# Something to install by hand is named, unless its command is on PATH: a
# PATH with only what the script uses, then with a vagrant too.
mkdir "$tmp/bin"
for c in bash env sed awk grep sort head xargs dirname id tr cat; do ln -s "$(command -v "$c")" "$tmp/bin/"; done
manual="manual Vagrant, from the AUR: https://aur.archlinux.org/packages/vagrant"
PATH=$tmp/bin has "manual" "$manual" arch e2e
PATH=$tmp/bin has "Ubuntu's Vagrant by hand" "manual Vagrant, from https://developer.hashicorp.com/vagrant/install (the VM tests run with Vagrant 2.4.9)" ubuntu e2e
printf '#!/bin/sh\n' > "$tmp/bin/vagrant"
chmod +x "$tmp/bin/vagrant"
PATH=$tmp/bin hasnt "manual, with vagrant on PATH" "$manual" arch e2e
# Ubuntu packages VirtualBox, so it isn't also named to install by hand.
vbox="manual VirtualBox, from https://www.virtualbox.org/wiki/Linux_Downloads (the VM tests run with VirtualBox 7.2)"
PATH=$tmp/bin has "Debian's VirtualBox by hand" "$vbox" debian e2e
PATH=$tmp/bin has "Ubuntu's VirtualBox" "package virtualbox" ubuntu e2e
PATH=$tmp/bin hasnt "Ubuntu's VirtualBox not by hand" "$vbox" ubuntu e2e

fails "packaging elsewhere" arch rpm
fails "packaging elsewhere" fedora deb
fails "unknown distribution" opensuse build
fails "unknown target" fedora no-such-target

[ $fail = 0 ] && echo "install-deps: ok"
exit $fail
