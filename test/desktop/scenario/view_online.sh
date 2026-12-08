#!/bin/bash
# View Online (issue #20) in the desktop's file manager (Dolphin or GNOME
# Files). The SFTP profile has no web interface, so this runs webviewd: a
# real daemon on a fake remote that has one, as OneDrive and Google Drive
# do, mounted at ~/Online. A stand-in browser (browser_spy.sh) records what
# would open. Run as vagrant in a desktop VM, after reset.sh:
#   vagrant ssh plasma -c /vagrant/scenario/view_online.sh
# Exits non-zero if any check fails. KEEP=1 leaves webviewd and the stand-in
# browser in place, for screenshots.
set -uo pipefail
S=/vagrant/scenario
A="insession python3 $S/atspi.py"
export XDG_RUNTIME_DIR=/run/user/1000 YDOTOOL_SOCKET=/run/ydotoold.sock
desktop=$(cat /etc/fetchmount-test-desktop)
W=~/Online
opened=~/logs/browser.log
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
view_is() { [ "$(getfattr --only-values -n user.fetchmount.view-online "$1" 2> /dev/null)" = "$2" ]; }
key() { ydotool key "$@" > /dev/null; }
escape() { key 1:1 1:0; }
# Up n times, then Enter: in a context menu, Up wraps to the last entry,
# Properties; our actions sit just above it, in order (2: our last).
choose_up() { for _ in $(seq "$1"); do key 103:1 103:0; sleep 0.2; done; key 28:1 28:0; }
# webviewd's daemon, without a profile in the config: called on the bus.
daemon() { busctl --user call org.fetchmount.Daemon.web /org/fetchmount/Daemon org.fetchmount.Daemon "$@"; }
if [ "$desktop" = plasma ]; then
  shown() { $A has dolphin "list item" "$1"; }
  # menu <item>: open the item's context menu; prints the actions offered.
  menu() { $S/context_menu.sh "$1"; }
else
  N=org.gnome.Nautilus
  log=~/logs/nautilus-ext.log
  shown() { $A has $N "table cell" "$1"; }
  menu() {
    local before
    before=$(wc -l < "$log")
    $A select $N "table cell" "$1" || return 1
    sleep 0.3
    key 42:1 68:1 68:0 42:0   # Shift+F10
    for _ in $(seq 20); do
      tail -n +"$((before + 1))" "$log" | grep -m1 ' actions ' && return 0
      sleep 0.2
    done
    return 1
  }
fi
browser_opened() { grep -qF -- "$1" "$opened"; }

cleanup() {
  pkill -x webviewd
  for _ in $(seq 50); do pgrep -x webviewd > /dev/null || break; sleep 0.2; done
  fusermount3 -u -z $W 2> /dev/null
  mv -f ~/.config/mimeapps.list.view-online ~/.config/mimeapps.list 2> /dev/null
  rm -f ~/.local/share/applications/fetchmount-test-browser.desktop
  [ "$desktop" = plasma ] && insession kbuildsycoca6 > /dev/null 2>&1
}

echo "== setup"
escape
# The folder under the mount holds the last run's files: a fresh start.
pkill -x webviewd; sleep 1; fusermount3 -u -z $W 2> /dev/null; rm -rf $W; mkdir -p $W
[ -e ~/.config/mimeapps.list.view-online ] || cp ~/.config/mimeapps.list ~/.config/mimeapps.list.view-online 2> /dev/null || touch ~/.config/mimeapps.list.view-online
mkdir -p ~/.local/share/applications
cat > ~/.local/share/applications/fetchmount-test-browser.desktop <<DESKTOP
[Desktop Entry]
Type=Application
Name=Test Browser
Exec=$S/browser_spy.sh %u
MimeType=text/html;x-scheme-handler/http;x-scheme-handler/https;
NoDisplay=true
DESKTOP
xdg-mime default fetchmount-test-browser.desktop text/html x-scheme-handler/http x-scheme-handler/https
[ "$desktop" = plasma ] && insession kbuildsycoca6 > /dev/null 2>&1
rm -f $opened
$S/launch.sh webviewd /fetchmount/bin/webviewd -profile web -local $W
eventually 20 "webviewd mounted, its items with IDs" view_is $W/Notes.txt 1
view_is $W/Documents 1 && pass "folders too" || fail "folders too"
view_is ~/Cloud/Documents/notes.txt 0 && pass "the SFTP profile has no web view" || fail "the SFTP profile has no web view"
$S/apps.sh $W > /dev/null
eventually 15 "the file manager shows the folder" shown Notes.txt

echo "== the menus"
menu Notes.txt > /tmp/menu.txt 2>&1
grep -q '"View Online"' /tmp/menu.txt && pass "View Online offered on a file in the cloud" || fail "menu of Notes.txt: $(cat /tmp/menu.txt)"
choose_up 2   # View Online, our last
id=$(daemon WebURL s $W/Notes.txt | sed -E 's/^s "(.*)"$/\1/')
case $id in https://fake.invalid/view/*) pass "WebURL gives the item's address" ;; *) fail "WebURL gave $id" ;; esac
eventually 10 "the browser opens it" browser_opened "$id"
escape
menu Documents > /tmp/menu.txt 2>&1
grep -q '"View Online"' /tmp/menu.txt && pass "and on a folder" || fail "menu of Documents: $(cat /tmp/menu.txt)"
escape
# A new file has no item ID until uploaded: syncing is paused meanwhile.
daemon Pause b true > /dev/null
echo new > $W/new.txt
# Dolphin doesn't watch a folder in network_mounts (#127) for changes made
# by other programs: F5 lists it again.
key 63:1 63:0
eventually 10 "the new file is shown" shown new.txt
menu new.txt > /tmp/menu.txt 2>&1
grep -q '"View Online"' /tmp/menu.txt && fail "View Online offered on a file not uploaded yet: $(cat /tmp/menu.txt)" || pass "no View Online on a file not uploaded yet"
escape
daemon Pause b false > /dev/null
# Uploaded, then listed again (the change feed's next check, or Sync Now):
# the listing brings its ID.
listed_with_id() { daemon Refresh > /dev/null && view_is $W/new.txt 1; }
eventually 20 "once uploaded and listed, it has View Online" listed_with_id


if [ -z "${KEEP:-}" ]; then
  cleanup
  $S/apps.sh > /dev/null
fi
exit $failed
