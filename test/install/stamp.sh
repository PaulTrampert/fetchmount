#!/bin/bash
# The tray and the GTK extensions are installed saying which build they
# are (VERSION and COMMIT, #96), and `fetchmount components` reads it back
# from the installed files. Without VERSION, they say dev. Runs as any
# user, into a temporary DESTDIR; needs bin/fetchmount (make build).
set -euo pipefail
cd "$(dirname "$0")/../.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
touch "$tmp/bin/fetchmountd" "$tmp/bin/fetchmount"

status=0
check() { # FILE VERSION COMMIT
  if ! grep -qx "VERSION = \"$2\"" "$1" || ! grep -qx "COMMIT = \"$3\"" "$1"; then
    echo "FAIL: $1 doesn't say $2 $3:"; grep -E '^(VERSION|COMMIT) =' "$1" || true
    status=1
  fi
}
files=(share/fetchmount/tray/fetchmount_tray/__init__.py share/{nautilus,nemo,caja}-python/extensions/fetchmount.py)

make -s install BIN="$tmp/bin" DESTDIR="$tmp/v" PREFIX=/usr VERSION=9.8.7-test COMMIT=abc1234
for f in "${files[@]}"; do check "$tmp/v/usr/$f" 9.8.7-test abc1234; done
# The shims still find fetchmount_fm in the prefix.
grep -q '"/usr/share/fetchmount/fm"' "$tmp/v/usr/share/nautilus-python/extensions/fetchmount.py" ||
  { echo "FAIL: the nautilus shim lost its path"; status=1; }

make -s install BIN="$tmp/bin" DESTDIR="$tmp/dev" PREFIX=/usr VERSION= COMMIT=
for f in "${files[@]}"; do check "$tmp/dev/usr/$f" dev ""; done

# fetchmount components finds them where XDG_DATA_DIRS says, with the
# version they were installed as.
json=$(XDG_DATA_HOME="$tmp/none" XDG_DATA_DIRS="$tmp/v/usr/share" bin/fetchmount components --json)
for c in tray nautilus nemo caja; do
  got=$(printf '%s' "$json" | python3 -c 'import json, sys
r = json.load(sys.stdin)
c = next(c for c in r["components"] if c["name"] == sys.argv[1])
print(c["installed"], c.get("version"), c.get("commit"))' "$c")
  if [ "$got" != "True 9.8.7-test abc1234" ]; then
    echo "FAIL: fetchmount components says $c is: $got"; status=1
  fi
done
[ $status = 0 ] && echo "ok: the tray and the extensions say the version and commit they were installed as"
exit $status
