#!/bin/bash
# fetchmount diagnostics (#94) in a desktop VM: the report finds this
# desktop's parts and their versions, marks the other desktop's missing,
# has fetchmount's recent log lines with a secret in them redacted, and
# shows in the About window's Diagnostics tab (#123). plasma.sh and gnome.sh
# run it; on its own, as vagrant, with the work profile running:
#   vagrant ssh plasma -c /vagrant/scenario/diagnostics.sh
set -uo pipefail
S=/vagrant/scenario
A="insession python3 $S/atspi.py"
T="insession python3 $S/traymenu.py"
APP=fetchmount-tray
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/1000} YDOTOOL_SOCKET=/run/ydotoold.sock
desktop=$(cat /etc/fetchmount-test-desktop)
failed=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1"; failed=1; }
eventually() {
  local secs=$1 what=$2; shift 2
  local end=$((SECONDS + secs))
  while ((SECONDS < end)); do
    if "$@" > /dev/null 2>&1; then pass "$what"; return 0; fi
    sleep 0.3
  done
  fail "$what"; return 1
}
key() { ydotool key "$@" > /dev/null; }

echo "== diagnostics"
# A line in fetchmount's journal with a secret in it, as a helper of
# fetchmount's would log it.
secret="ya29.a0Diagnostics$RANDOM$RANDOM"
echo "refresh failed: access_token=$secret" | systemd-cat -t fetchmount-test
sleep 1
text=$(insession fetchmount diagnostics)
echo "$text" | sed -n '/^== System ==/,/^$/p'
grep -q "Read the report before you share it" <<< "$text" && pass "it starts with the privacy notice" ||
  fail "it starts with the privacy notice"
grep -q -- "$secret" <<< "$text" && fail "the secret is redacted" || pass "the secret is redacted"
grep -q "fetchmount-test: refresh failed: access_token=<redacted>" <<< "$text" &&
  pass "the line is there, redacted" || fail "the line is there, redacted"

if [ "$desktop" = plasma ]; then
  have="distribution kernel session fusermount3 libfuse systemd plasma kio dolphin qt python pyside6"
  missing="gnome-shell nautilus"
else
  have="distribution kernel session fusermount3 libfuse systemd gnome-shell nautilus glib gvfs qt python pyside6"
  missing="plasma dolphin kio"
fi
insession fetchmount diagnostics --json --log-lines 0 | python3 -c '
import json, sys
r = json.load(sys.stdin)
have, missing = sys.argv[1].split(), sys.argv[2].split()
by = {d["name"]: d for d in r["system"]}
failed = False
def check(ok, what):
    global failed
    print(("PASS  " if ok else "FAIL  ") + what)
    failed |= not ok
for n in have:
    d = by[n]
    check(d["installed"] and d.get("version") and not d.get("error"), "%s: %s" % (n, d.get("version") or d))
for n in missing:
    check(not by[n]["installed"] and not by[n].get("error"), "%s is missing, not an error" % n)
check(not r["logs"]["lines"], "--log-lines 0 leaves the logs out")
check(any(c["name"] == "tray" and c["installed"] for c in r["components"]["components"]), "the components are in it")
sys.exit(1 if failed else 0)
' "$have" "$missing" || failed=1

echo "== the About window's Diagnostics tab"
if [ "$desktop" = plasma ]; then
  $T activate
else
  $T click "Open fetchmount…"
fi
eventually 10 "the app window opens" $A has $APP button "Add Folder…"
# Qt doesn't put an open menu on the accessibility bus: its only entry,
# About fetchmount, is chosen with Down and Enter. Wayland opens a menu
# only for a window that has just had input: a key press first.
open_about() {
  key 42:1 42:0
  $A do $APP button "Main menu" || return 1
  sleep 1
  key 108:1 108:0; sleep 0.2; key 28:1 28:0
  for _ in $(seq 10); do $A has $APP "page tab" Diagnostics && return 0; sleep 0.3; done
  key 1:1 1:0   # Escape: a menu left open
  return 1
}
eventually 20 "About fetchmount opens the About window" open_about
$A has $APP text "Diagnostics report, not read yet" && pass "the report isn't read before its tab opens" ||
  fail "the report isn't read before its tab opens"
sleep "${PACE:-0}"
$A select $APP "page tab" Diagnostics || fail "select the Diagnostics tab"
eventually 60 "the Diagnostics tab shows the report" $A has $APP text "Diagnostics report"
sleep "${PACE:-0}"
eventually 5 "it closes" bash -c "$A do $APP button Close && ! $A has $APP 'page tab' Diagnostics"

if ((failed)); then echo "DIAGNOSTICS FAILED"; exit 1; fi
