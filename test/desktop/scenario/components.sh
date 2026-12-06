#!/bin/bash
# fetchmount components (#96) as installed in a desktop VM: this
# desktop's components are found, and every component found was built as
# the CLI was, and so was the running daemon; `fetchmount --info` (#97)
# lists them, and the running profile. (`make install` puts the GTK
# extensions in on Plasma too; the rpms don't.) plasma.sh and gnome.sh run
# it; on its own, as vagrant:
#   vagrant ssh plasma -c /vagrant/scenario/components.sh
set -uo pipefail
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/1000}
if [ "$(cat /etc/fetchmount-test-desktop)" = plasma ]; then
  installed="fetchmount fetchmountd tray dolphin"
else
  installed="fetchmount fetchmountd tray nautilus nemo caja"
fi
echo "== components"
fetchmount components
fetchmount components --json | python3 -c '
import json, sys
r = json.load(sys.stdin)
installed = sys.argv[1].split()
by = {c["name"]: c for c in r["components"]}
failed = False
def check(ok, what):
    global failed
    print(("PASS  " if ok else "FAIL  ") + what)
    failed |= not ok
check(r["version"] not in ("", "dev") and r["commit"] != "", "the CLI says its version and commit: %s %s" % (r["version"], r["commit"]))
for n in installed:
    check(by[n]["installed"], "%s is installed" % n)
for n, c in by.items():
    if c["installed"]:
        check(c.get("version") == r["version"] and c.get("commit") == r["commit"] and not c["mismatch"],
              "%s is built as the CLI (%s)" % (n, c))
work = [d for d in r["daemons"] if d["profile"] == "work"]
check(len(work) == 1 and work[0].get("version") == r["version"] and work[0].get("commit") == r["commit"]
      and not work[0]["mismatch"], "the running daemon of work is the same build (%s)" % work)
sys.exit(1 if failed else 0)
' "$installed" || failed=1

echo "== --info"
version=$(fetchmount --version)
info=$(fetchmount --info --no-logo)
echo "$info"
check() {
  if grep -qE "$1" <<<"$info"; then echo "PASS  --info: $2"; else echo "FAIL  --info: $2"; failed=1; fi
}
check "^fetchmount $version \\([0-9a-f]+\\)$" "says the CLI's version and commit"
check "^  Daemon +$version " "lists the daemon's build"
check "^  work +running, fetchmountd $version " "says work's daemon is running, and its build"
if fetchmount --info | grep -q $'\e'; then echo "FAIL  --info: colour in a pipe"; failed=1; fi
exit ${failed:-0}
