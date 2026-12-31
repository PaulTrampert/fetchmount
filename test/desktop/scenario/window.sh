#!/bin/bash
# M6 on either desktop (PLAN.md §14, exit criteria: a folder is added,
# shown and removed from the app's window; a refused sign-in shows as
# "needs sign-in" there and is fixed from it). Run as vagrant in a desktop
# VM after provisioning:
#   vagrant ssh plasma -c /vagrant/scenario/window.sh
# Everything goes through the accessibility bus (AT-SPI) and the tray's
# D-Bus menu: no pointer clicks, so it runs the same on X11 and Wayland.
# Exits non-zero if any check fails.
set -uo pipefail
S=/vagrant/scenario
A="insession python3 $S/atspi.py"
T="insession python3 $S/traymenu.py"
APP=fetchmount-tray
export XDG_RUNTIME_DIR=/run/user/1000 YDOTOOL_SOCKET=/run/ydotoold.sock
desktop=$(cat /etc/fetchmount-test-desktop)
LOCAL=~/GuiDocs
failed=0

pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1"; failed=1; }
# eventually <seconds> <description> <command…>: re-runs the command (so
# nothing in it is evaluated only once) until it succeeds.
eventually() {
  local secs=$1 what=$2; shift 2
  local end=$((SECONDS + secs))
  while ((SECONDS < end)); do
    if "$@" > /dev/null 2>&1; then pass "$what"; return 0; fi
    sleep 0.3
  done
  fail "$what"; return 1
}
# focused [app]: its window has the keyboard focus. ydotool's keys go to
# whichever window has it, so check before sending any.
focused() { $A active "${1:-$APP}"; }
shows() { $A has $APP "$1" "$2"; }
# PACE=<seconds>: wait after each action, for a recording (record.sh).
pace() { sleep "${PACE:-0}"; }
press() { pace; $A do $APP button "$1" || fail "press $1"; }
type_in() { pace; $A settext $APP text "$1" "$2" || fail "type into $1"; }
status_is() { [ "$(getfattr --only-values -n user.fetchmount.status "$1" 2> /dev/null)" = "$2" ]; }
profile_is() { fetchmount profile list --json | python3 -c "
import json, sys
rows = {r['name']: r for r in json.load(sys.stdin)}
sys.exit(0 if $1 else 1)"; }
app_remote() { fetchmount remote show "$1" --json 2> /dev/null | grep -q '"Set up by the fetchmount app"'; }
keys() { sudo install -m600 -o remote -g remote "$@" /home/remote/.ssh/authorized_keys; }

echo "== setup"
trap 'keys /home/vagrant/.ssh/fetchmount_key.pub' EXIT   # whatever happens, the key works again
# Leftovers of an earlier run: only what this scenario makes.
fetchmount profile remove gui --delete-files --yes --force > /dev/null 2>&1 || true
for r in gui SFTP-SSH SFTP-SSH-2; do app_remote $r && fetchmount remote delete $r > /dev/null; done
keys /home/vagrant/.ssh/fetchmount_key.pub
$S/reset.sh || { echo "reset failed"; exit 1; }
if [ "$desktop" = gnome ]; then
  ydotool key 1:1 1:0 > /dev/null   # Escape: the overview GNOME opens at login
  insession gnome-extensions enable appindicatorsupport@rgcjonas.gmail.com
fi
$S/apps.sh > /dev/null
eventually 15 "tray item registered" $T info
# apps.sh waits for the file manager's process, not its window. A window
# that comes up after the app's covers it and takes the focus, and the keys
# below would then open files in the file manager (#171).
[ "$desktop" = gnome ] && fm=org.gnome.Nautilus || fm=dolphin
eventually 15 "the file manager's window is up" focused $fm

echo "== the window"
if [ "$desktop" = plasma ]; then
  $T activate
  what="a left click on the icon opens the window"
else
  $T click "Open fetchmount…"   # GNOME: a click only opens the menu
  what="Open fetchmount… opens the window"
fi
eventually 10 "$what" shows button "Add Folder…"
eventually 10 "and gives it the focus" focused
eventually 10 "it lists the work folder" shows label "work"
eventually 5 "with its account" shows label "SFTP (SSH) · remote@127.0.0.1 · /data…*"
# SFTP has no website to show the folder on (#147).
eventually 5 "it can be opened" shows button "Open Folder"
shows button "View Online" && fail "no View Online on an SFTP folder" || pass "no View Online on an SFTP folder"
grep -q "View Online" <($T labels) && fail "nor in the tray's menu" || pass "nor in the tray's menu"

echo "== about"
# The window's main menu has one entry, About fetchmount: Down and Enter.
# Qt doesn't put the open menu on the accessibility bus (see below).
open_about() {
  focused || return 1
  ydotool key 42:1 42:0 > /dev/null
  $A do $APP button "Main menu" || return 1
  sleep 1
  ydotool key 108:1 108:0 > /dev/null; sleep 0.2; ydotool key 28:1 28:0 > /dev/null
  for _ in $(seq 10); do shows "page tab" Components && return 0; sleep 0.3; done
  ydotool key 1:1 1:0 > /dev/null   # Escape: a menu left open
  return 1
}
eventually 20 "the main menu opens the About window, read from fetchmount about" open_about
eventually 5 "with a Copy button" shows button Copy
pace; $A select $APP "page tab" Components
eventually 5 "Components lists the tray" shows "table cell" "Tray and app"
pace; $A select $APP "page tab" "This Computer"
eventually 5 "This Computer lists the work profile" shows "table cell" work
shows "page tab" Diagnostics && pass "it has a Diagnostics tab" || fail "it has a Diagnostics tab"
fetchmount about | grep -qE '^  work +running, fetchmountd ' && pass "fetchmount about says work runs" || fail "fetchmount about says work runs"
fetchmount about | grep -q '^  tray .*/share/fetchmount/tray/' && pass "and finds the tray" || fail "and finds the tray"
[ -f "$(dirname "$(fetchmount components --json | python3 -c "import json,sys; print(next(c['path'] for c in json.load(sys.stdin)['components'] if c['name']=='tray'))")")/fetchmount-hero-stacked.svg" ] &&
  pass "the hero is installed with the tray" || fail "the hero is installed with the tray"
# Not grep -q on the pipe: it stops reading, and with pipefail the
# writer's SIGPIPE fails the check.
grep -q '^github.com/rclone/rclone ' <(fetchmount about --licenses) && pass "the license texts include rclone's" ||
  fail "the license texts include rclone's"
press Close
eventually 5 "Close closes it" bash -c "! $A has $APP 'page tab' Components"

echo "== add a folder"
press "Add Folder…"
eventually 10 "the add dialog opens" shows "list item" "SFTP (SSH)"
pace; $A select $APP "list item" "SFTP (SSH)"
press Next
eventually 5 "server page" shows text Server
type_in Server 127.0.0.1
press Next
eventually 5 "sign-in page" shows text "User name"
type_in "User name" remote
type_in "Key file" /home/vagrant/.ssh/fetchmount_key
press Next
eventually 30 "signed in: the remote's folders are listed" shows "table cell" data
app_remote SFTP-SSH && pass "the remote is marked as the app's" || fail "the remote is marked as the app's"
pace; $A select $APP "table cell" data
press Next
eventually 5 "local folder page" shows text "Local folder"
type_in Name gui
type_in "Local folder" "$LOCAL"
press "Add Folder"
eventually 30 "the profile is set up and running" profile_is "rows.get('gui', {}).get('state') == 'running'"
eventually 15 "the folder shows the remote's files, cloud-only" status_is "$LOCAL/Documents/notes.txt" cloud-only
fetchmount remote show SFTP-SSH > /dev/null 2>&1 && fail "the remote took the folder's name" || pass "the remote took the folder's name"
eventually 10 "the window lists the new folder" shows label gui
eventually 10 "the dialog closed" bash -c "! $A has $APP text 'Local folder'"

echo "== remove the folder"
# Wayland opens a menu only for a window that has just had input: a key
# press first. Qt doesn't put the open menu on the accessibility bus, so
# its last entry, Remove…, is chosen with Up (which wraps) and Enter.
key() { ydotool key "$@" > /dev/null; }
# A new folder's row is rebuilt as its status comes in, which closes an
# open menu (or leaves the button pressed a stale one): try again until
# the dialog is up.
open_remove() {
  focused || return 1
  key 42:1 42:0
  $A do $APP button "More actions for gui" || return 1
  sleep 1
  key 103:1 103:0; sleep 0.2; key 28:1 28:0
  for _ in $(seq 10); do shows button Remove && return 0; sleep 0.3; done
  key 1:1 1:0   # Escape: a menu left open
  return 1
}
eventually 20 "the remove dialog opens" open_remove
press Remove
eventually 30 "the profile is gone" profile_is "'gui' not in rows"
eventually 5 "the app's remote is gone with it" bash -c "! fetchmount remote show gui"
eventually 5 "the window no longer lists it" bash -c "! $A has $APP label gui"
[ -d "$LOCAL" ] && ! mountpoint -q "$LOCAL" && pass "the local folder is kept, unmounted" || fail "the local folder is kept, unmounted"
profile_is "rows['work']['state'] == 'running'" && pass "work is untouched" || fail "work is untouched"
# Never through a mount: the daemon would delete the remote's files too.
mountpoint -q "$LOCAL" || rm -rf "$LOCAL"

echo "== needs sign-in"
# The key is refused from now on; dropping the open SSH connections makes
# the daemon connect again (rclone keeps a pool).
sudo rm -f /home/remote/.ssh/authorized_keys
sudo pkill -u remote || true
fetchmount refresh work > /dev/null 2>&1
eventually 30 "a refused key shows as needs sign-in" shows button "Sign In Again…"
eventually 5 "the tray asks for attention" bash -c "$T info | grep -q '^icon: fetchmount-tray-attention$'"
keys /home/vagrant/.ssh/fetchmount_key.pub
$A do $APP button "Sign In Again…"
eventually 10 "Sign In Again… opens the connection" shows text "User name"
press Save
eventually 30 "saving restarts it: signed in again" bash -c "! $A has $APP button 'Sign In Again…'"
eventually 10 "work is online again" profile_is "rows['work'].get('daemon', {}).get('connectivity') == 'online'"


echo
if ((failed)); then echo "SCENARIO FAILED"; exit 1; fi
echo "SCENARIO PASSED"
