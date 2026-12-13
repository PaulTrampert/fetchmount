#!/bin/bash
# Builds the deb packages (#27) from the per-package install targets, so
# they hold the same files as the Arch and Fedora packages:
#   fetchmount            install-cli
#   fetchmount-tray       install-tray
#   fetchmount-dolphin    install-dolphin (links against this release's KF6)
#   fetchmount-nautilus, fetchmount-nemo, fetchmount-caja
# Run it through `make deb`, on the Debian or Ubuntu release the packages
# are for: the Dolphin plugins are compiled here, and every package's
# version names the release (see deb_version). Writes dist/deb/*.deb.
#
# The packages are assembled with dpkg-deb rather than dpkg-buildpackage:
# the files already come from make, and a debian/ directory would only
# wrap the same make calls (and dh's Go support wants packaged Go
# dependencies, which isn't a goal, PLAN.md M8).
#
# Needs: bin/fetchmountd and bin/fetchmount (make build), dpkg-dev, and
# for the Dolphin plugins cmake, g++, extra-cmake-modules, qt6-base-dev,
# libkf6kio-dev, libkf6bookmarks-dev, libkf6coreaddons-dev and libkf6i18n-dev.
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${VERSION:?VERSION is unset (make deb sets it)}"
BIN=${BIN:-bin}
OUT=${OUT:-dist/deb}
MAINTAINER="Paul Trampert <5550942+PaulTrampert@users.noreply.github.com>"
HOMEPAGE=https://github.com/PaulTrampert/fetchmount

# The project's version (#31) as a Debian version:
#   0.0.2                  0.0.2           a release
#   0.0.2-branch-3         0.0.2~branch.3  a branch build: ~ sorts it before 0.0.2
#   v0.0.1-4-gabc1234      0.0.1+git.4.gabc1234   git describe after a tag
#   abc1234[-dirty]        0.0.0~gabc1234[.dirty] git describe with no tag
# Characters a Debian version can't hold (- / _ and others) become dots.
deb_version() {
  local v=${1#v} re_describe='^([0-9]+\.[0-9]+\.[0-9]+)-([0-9]+)-g([0-9a-f]+)(-dirty)?$'
  if [[ $v =~ $re_describe ]]; then
    v="${BASH_REMATCH[1]}+git.${BASH_REMATCH[2]}.g${BASH_REMATCH[3]}${BASH_REMATCH[4]:+.dirty}"
  elif [[ $v =~ ^([0-9]+\.[0-9]+\.[0-9]+)-(.+)$ ]]; then
    v="${BASH_REMATCH[1]}~${BASH_REMATCH[2]}"
  elif [[ ! $v =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    # Not a version at all: a commit hash, which may start with a digit.
    v="0.0.0~g$v"
  fi
  printf '%s' "$v" | sed 's/[^A-Za-z0-9.+~]/./g'
}

# The release the packages are built for, appended to every version so that
# the per-release builds of a version have different file names (they're all
# attached to one GitHub release) and sort as Debian's own +debN builds do.
# (In a subshell: os-release sets VERSION too.)
suffix=$(. /etc/os-release && case $ID in
  debian) echo "+deb${VERSION_ID%%.*}" ;;
  ubuntu) echo "+ubuntu${VERSION_ID}" ;;
esac)
[ -n "$suffix" ] || { echo "build.sh: not Debian or Ubuntu" >&2; exit 1; }
version="$(deb_version "$VERSION")$suffix"
arch=$(dpkg --print-architecture)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$OUT"
rm -f "$OUT"/*.deb

changelog_date=$(date -R -d "@${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct 2>/dev/null || date +%s)}")

# package NAME ARCH "Depends" "other control fields" "Short description" "Long description"
# Packs $work/NAME, already holding the package's files.
package() {
  local name=$1 pkgarch=$2 depends=$3 extra=$4 short=$5 long=$6
  local root=$work/$name doc=$work/$name/usr/share/doc/$name
  install -dm755 "$doc"
  {
    printf 'Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/\n'
    printf 'Upstream-Name: fetchmount\nSource: %s\n\n' "$HOMEPAGE"
    printf 'Files: *\nCopyright: 2026 Paul Trampert\nLicense: Expat\n'
    # The licence text after its title and copyright line.
    sed -n '5,$p' LICENSE | sed 's/^$/./; s/^/ /'
  } > "$doc/copyright"
  printf 'fetchmount (%s) unstable; urgency=medium\n\n  * Built from upstream version %s.\n\n -- %s  %s\n' \
    "$version" "$VERSION" "$MAINTAINER" "$changelog_date" | gzip -9n > "$doc/changelog.gz"
  chmod 644 "$doc/changelog.gz"

  install -dm755 "$root/DEBIAN"
  # Files under /etc are the admin's to change: dpkg keeps their edits.
  if [ -d "$root/etc" ]; then
    (cd "$root" && find etc -type f | sed 's|^|/|') > "$root/DEBIAN/conffiles"
  fi
  {
    echo "Package: $name"
    echo "Version: $version"
    echo "Architecture: $pkgarch"
    echo "Maintainer: $MAINTAINER"
    echo "Installed-Size: $(du -sk --exclude=DEBIAN "$root" | cut -f1)"
    echo "Depends: $depends"
    [ -z "$extra" ] || printf '%s\n' "$extra"
    echo "Section: utils"
    echo "Priority: optional"
    echo "Homepage: $HOMEPAGE"
    echo "Description: $short"
    printf '%s\n' "$long" | fmt -w 78 | sed 's/^$/./; s/^/ /'
  } > "$root/DEBIAN/control"
  # Directories 755 and files 644 or 755, whatever the umask was.
  find "$root" -type d -exec chmod 755 {} +
  find "$root" -type f ! -perm -u+x -exec chmod 644 {} +
  find "$root" -type f -perm -u+x -exec chmod 755 {} +
  dpkg-deb --root-owner-group -Zxz --build "$root" "$OUT/${name}_${version}_${pkgarch}.deb"
}

about="fetchmount makes a folder on a remote store (OneDrive, Google Drive,
Nextcloud, SFTP, WebDAV and the other services rclone supports) look like
a local folder. File content is downloaded the first time a program reads
it, and changes sync both ways."

stage() { make -s "install-$1" BIN="$BIN" DESTDIR="$work/$2" PREFIX=/usr SYSCONFDIR=/etc; }

stage cli fetchmount
# The binaries are static (CGO_ENABLED=0, the Makefile says why): no shared
# library dependencies, and lintian is told that's intended.
install -dm755 "$work/fetchmount/usr/share/lintian/overrides"
printf '%s\n' "statically-linked-binary [usr/bin/fetchmount]" "statically-linked-binary [usr/bin/fetchmountd]" \
  > "$work/fetchmount/usr/share/lintian/overrides/fetchmount"
package fetchmount "$arch" "fuse3, systemd" \
  "Recommends: fetchmount-tray, xdg-utils" \
  "on-demand sync of rclone remotes into a local folder" \
  "$about

This package has the daemon (fetchmountd, a systemd user service), the
fetchmount command and the icons. The tray app and the file manager
plugins are in their own packages."

# The tray's imports: PySide6 (QtCore, QtGui, QtWidgets, shiboken6, which
# python3-pyside6.qtcore pulls in) and dbus-python with its GLib main loop.
# Qt's SVG plugins, which PySide6 doesn't bring, draw the icons and the
# About window's hero (#148).
# fetchmount_fm.py, which the GTK extensions share, is here too; its
# GObject introspection dependency is on the extensions.
stage tray fetchmount-tray
package fetchmount-tray all \
  "fetchmount (= $version), python3, python3-pyside6.qtcore, python3-pyside6.qtgui, python3-pyside6.qtwidgets, python3-dbus, qt6-svg-plugins" \
  "Suggests: gnome-shell-extension-appindicator" \
  "tray app for fetchmount" \
  "$about

This package has the tray icon and the app that adds, edits and removes
synced folders and settles conflicts. GNOME shows tray icons only with
the AppIndicator extension."

fm_package() {
  local fm=$1 bindings=$2 title=$3
  stage "$fm" "fetchmount-$fm"
  package "fetchmount-$fm" all \
    "fetchmount-tray (= $version), python3-gi, $bindings" \
    "Enhances: $fm" \
    "$title extension for fetchmount" \
    "$about

This package shows fetchmount's sync state as emblems in $title and adds
its actions (always keep on this device, free up space, download now,
resolve conflict) to the context menu. On Plasma, each folder is also in
the Places panel, with its icon."
}
fm_package nautilus "python3-nautilus (>= 4)" "Files (Nautilus)"
fm_package nemo nemo-python Nemo
fm_package caja python3-caja Caja

# The Dolphin plugins, against this release's KF6. A build directory of
# their own, so that a developer's desktop/dolphin/build isn't reused.
# They say the version and commit the other packages do (fetchmount
# components).
rm -rf "$work/dolphin-build"
cmake -S desktop/dolphin -B "$work/dolphin-build" -DCMAKE_INSTALL_PREFIX=/usr \
  -DCMAKE_BUILD_TYPE=Release -DBUILD_TESTING=OFF \
  -DFETCHMOUNT_VERSION="$VERSION" -DFETCHMOUNT_COMMIT="$(git rev-parse --short HEAD 2>/dev/null)" >/dev/null
cmake --build "$work/dolphin-build" -j"$(nproc)" >/dev/null
DESTDIR="$work/fetchmount-dolphin" cmake --install "$work/dolphin-build" >/dev/null
# The plugins, and fetchmount-places (the folders in the Places panel).
dolphin_elfs=$(find "$work/fetchmount-dolphin" \( -name '*.so' -o -path '*/bin/*' \) -type f)
# shellcheck disable=SC2086
strip --strip-unneeded --remove-section=.comment --remove-section=.note $dolphin_elfs
# dpkg-shlibdeps reads debian/control; a stand-in is enough.
mkdir -p "$work/shlibs/debian"
printf 'Source: fetchmount\n\nPackage: fetchmount-dolphin\nArchitecture: any\n' > "$work/shlibs/debian/control"
# shellcheck disable=SC2086
shlibs=$(cd "$work/shlibs" && dpkg-shlibdeps -O $dolphin_elfs | sed -n 's/^shlibs:Depends=//p')
[ -n "$shlibs" ] || { echo "build.sh: dpkg-shlibdeps found no dependencies" >&2; exit 1; }
# The plugins talk only to the daemon, over D-Bus, so the tray is
# recommended (it's how folders are added and problems shown), not required.
package fetchmount-dolphin "$arch" "fetchmount (= $version), $shlibs" \
  "Recommends: fetchmount-tray
Enhances: dolphin" \
  "Dolphin plugins for fetchmount" \
  "$about

This package shows fetchmount's sync state as emblems in Dolphin and adds
its actions (always keep on this device, free up space, download now,
resolve conflict) to the context menu."

ls -1 "$OUT"
