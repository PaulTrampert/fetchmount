#!/bin/bash
# Builds the binary rpms on Fedora, from this checkout, into dist/rpm/:
#   make rpm [VERSION=0.0.2]
# Needs rpm-build, the spec's BuildRequires, and Go (go.mod's version) on
# PATH. The rpm Version is mapped from VERSION by version.sh. No source rpm:
# the build downloads the Go modules, so it couldn't be rebuilt offline.
set -euo pipefail
cd "$(dirname "$0")/../.."
version=$(packaging/rpm/version.sh "$1")
out=$PWD/dist/rpm
rm -rf "$out"
# rpm's work tree goes outside the checkout: built in place, its build
# directory is a link back to the checkout, and cmake follows it in a loop.
top=$(mktemp -d)
trap 'rm -rf "$top"' EXIT
# A CMake cache from another build (the host's, another prefix) would be
# reused by install-dolphin.
rm -rf desktop/dolphin/build
rpmbuild -bb --build-in-place \
  --define "_topdir $top" \
  --define "_rpmdir $out" \
  --define "_build_name_fmt %%{NAME}-%%{VERSION}-%%{RELEASE}.%%{ARCH}.rpm" \
  --define "fm_version $version" \
  --define "fm_build_version $1" \
  packaging/rpm/fetchmount.spec
ls "$out"/*.rpm
