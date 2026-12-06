#!/bin/bash
# fetchmount components (#96) as installed in a desktop VM: every
# component this desktop's install has is found and was built as the CLI
# was, and so was the running daemon; the other desktop's plugins aren't
# installed. plasma.sh and gnome.sh run it; on its own, as vagrant:
#   vagrant ssh plasma -c /vagrant/scenario/components.sh
set -uo pipefail
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/1000}
if [ "$(cat /etc/fetchmount-test-desktop)" = plasma ]; then
  installed="fetchmount fetchmountd tray dolphin" absent="nautilus nemo caja"
else
  installed="fetchmount fetchmountd tray nautilus nemo caja" absent="dolphin"
fi
echo "== components"
fetchmount components
fetchmount components --json | python3 -c '
import json, sys
r = json.load(sys.stdin)
installed, absent = sys.argv[1].split(), sys.argv[2].split()
by = {c["name"]: c for c in r["components"]}
failed = False
def check(ok, what):
    global failed
    print(("PASS  " if ok else "FAIL  ") + what)
    failed |= not ok
check(r["version"] not in ("", "dev") and r["commit"] != "", "the CLI says its version and commit: %s %s" % (r["version"], r["commit"]))
for n in installed:
    c = by[n]
    check(c["installed"] and c.get("version") == r["version"] and c.get("commit") == r["commit"] and not c["mismatch"],
          "%s is installed, built as the CLI (%s)" % (n, c))
for n in absent:
    check(not by[n]["installed"], "%s is not installed" % n)
work = [d for d in r["daemons"] if d["profile"] == "work"]
check(len(work) == 1 and work[0].get("version") == r["version"] and work[0].get("commit") == r["commit"]
      and not work[0]["mismatch"], "the running daemon of work is the same build (%s)" % work)
sys.exit(1 if failed else 0)
' "$installed" "$absent"
