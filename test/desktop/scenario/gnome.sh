#!/bin/bash
# M3b on GNOME (PLAN.md §14, exit criteria: badges update live in GNOME
# Files; the tray works on GNOME with the AppIndicator extension). Run as
# vagrant in the fedora-gnome VM:
#   vagrant ssh fedora-gnome -c /vagrant/scenario/gnome.sh
# Exits non-zero if any check fails. Screenshots are taken from the host
# (shot.sh); this script only drives and checks.
set -uo pipefail
S=/vagrant/scenario
A="insession python3 $S/atspi.py"
T="insession python3 $S/traymenu.py"
N=org.gnome.Nautilus
export XDG_RUNTIME_DIR=/run/user/1000 YDOTOOL_SOCKET=/run/ydotoold.sock
C=~/Cloud
log=~/logs/nautilus-ext.log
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
status_is() { [ "$(getfattr --only-values -n user.fetchmount.status "$1" 2> /dev/null)" = "$2" ]; }
info_is() { fetchmount info | grep -q "^$1: *$2\$"; }
icon_is() { $T info | grep -q "^icon: fetchmount-tray-$1\$"; }
logged() { grep -q -- "$1" "$log"; }
menu_has() { $T labels | sed 's/^ *//' | grep -qx -- "$1"; }
shown() { $A has $N "table cell" "$1"; }
key() { ydotool key "$@" > /dev/null; }
escape() { key 1:1 1:0; }
daemon_logged() { journalctl --user -u fetchmountd@work --no-pager -o cat --since "$start" | grep -q -- "$1"; }
# choose_up <n>: Up n times, then Enter. In a context menu, Up wraps to the
# last entry, Properties; our actions sit just above it, in order.
choose_up() { for _ in $(seq "$1"); do key 103:1 103:0; sleep 0.2; done; key 28:1 28:0; }
pinned_is() { [ "$(getfattr --only-values -n user.fetchmount.pinned "$1" 2> /dev/null)" = "$2" ]; }
# go <folder>: show a folder in Nautilus (Ctrl+L, the location bar).
go() { key 29:1 38:1 38:0 29:0; sleep 0.4; ydotool type "$1" > /dev/null; key 28:1 28:0; }
# menu <item>: select an item and open its context menu (Shift+F10); prints
# the actions the extension offered (from its log: Nautilus doesn't name
# popover menu items on the accessibility bus).
menu() {
  local before
  before=$(wc -l < "$log")
  $A select $N "table cell" "$1" || return 1
  sleep 0.3
  key 42:1 68:1 68:0 42:0
  for _ in $(seq 20); do
    tail -n +"$((before + 1))" "$log" | grep -m1 ' actions ' && return 0
    sleep 0.2
  done
  return 1
}

echo "== setup"
escape   # the overview GNOME opens at login
insession gnome-extensions enable appindicatorsupport@rgcjonas.gmail.com
$S/reset.sh || { echo "reset failed"; exit 1; }
# Which build each component is, now that the daemon has just started.
$S/components.sh || failed=1
start=$(date '+%Y-%m-%d %H:%M:%S')
$S/apps.sh $C/Photos > /dev/null
eventually 15 "tray item registered (AppIndicator extension)" $T info
eventually 15 "GNOME Files on the accessibility bus" shown photo-1.jpg
gsettings get org.freedesktop.Tracker3.Miner.Files ignored-directories | grep -q "'$C'" &&
  pass "the mount is excluded from LocalSearch" || fail "the mount is excluded from LocalSearch"

echo "== badges"
eventually 10 "cloud-only badges on every photo" bash -c "[ \$(grep -c 'overlay .*/photo-.* emblem-fetchmount-cloud-only' $log) -ge 6 ]"
sleep 3   # give the thumbnailer its chance
eventually 5 "thumbnailer refused (no_hydrate)" daemon_logged 'no_hydrate.*thumbnailer'
for i in 1 2 3 4 5 6; do status_is $C/Photos/photo-$i.jpg cloud-only || fail "photo-$i.jpg was downloaded by browsing"; done
pass "browsing Photos downloads nothing"
go $C/Documents
eventually 10 "GNOME Files in Documents" shown archive.bin
sleep 3
# archive.bin's name doesn't settle its type: GIO sniffs its content, as a
# probe (O_NOATIME), which never downloads.
eventually 5 "content sniffing refused (O_NOATIME)" daemon_logged "probes (opened with O_NOATIME"
for f in archive.bin budget.csv notes.txt report.md; do status_is $C/Documents/$f cloud-only || fail "$f was downloaded by browsing"; done
pass "browsing Documents downloads nothing"
go $C/Photos
eventually 10 "back in Photos" shown photo-1.jpg

echo "== live badges"
cat $C/Photos/photo-1.jpg > /dev/null
eventually 5 "download repaints the badge as local" logged 'repaint .*/photo-1.jpg emblem-fetchmount-local'
cat $C/Photos/photo-2.jpg > /dev/null
echo "edit" >> $C/Photos/photo-2.jpg
eventually 5 "local edit repaints as pending-upload" logged 'repaint .*/photo-2.jpg emblem-fetchmount-pending-upload'
eventually 10 "upload repaints back to local" bash -c "grep 'repaint .*/photo-2.jpg' $log | tail -1 | grep -q emblem-fetchmount-local"

echo "== remote changes reach GNOME Files (inotify events from the mount)"
sudo -u remote cp /home/remote/data/Photos/photo-6.jpg /home/remote/data/Photos/photo-7.jpg
fetchmount refresh > /dev/null
eventually 15 "a remote addition appears" shown photo-7.jpg
eventually 5 "with a cloud-only badge" logged 'overlay .*/photo-7.jpg emblem-fetchmount-cloud-only'
sudo -u remote rm /home/remote/data/Photos/photo-7.jpg
fetchmount refresh > /dev/null
eventually 15 "a remote deletion disappears" bash -c "! $A has $N 'table cell' photo-7.jpg"

echo "== context menu"
menu photo-4.jpg > /tmp/menu.txt 2>&1
grep -q "\['Download Now', 'Pin'\]$" /tmp/menu.txt && pass "Download Now and Pin offered on a cloud-only file" || fail "menu of a cloud-only file: $(cat /tmp/menu.txt)"
status_is $C/Photos/photo-4.jpg cloud-only && pass "opening the menu downloads nothing" || fail "opening the menu downloads nothing"
choose_up 3   # Download Now
eventually 10 "Download Now downloads it" status_is $C/Photos/photo-4.jpg local

echo "== pin and free (M7a)"
menu photo-1.jpg > /tmp/menu.txt 2>&1
grep -q "\['Pin', 'Free Up Space'\]$" /tmp/menu.txt && pass "a local file offers Pin and Free Up Space" || fail "menu of a local file: $(cat /tmp/menu.txt)"
choose_up 3   # Pin
eventually 10 "Pin makes it pinned" status_is $C/Photos/photo-1.jpg pinned
eventually 5 "GNOME Files badges it as pinned" logged 'repaint .*/photo-1.jpg emblem-fetchmount-pinned'
menu photo-1.jpg > /tmp/menu.txt 2>&1
grep -q "'Unpin'" /tmp/menu.txt && pass "a pinned file offers Unpin" || fail "menu of a pinned file: $(cat /tmp/menu.txt)"
choose_up 2   # Free Up Space
eventually 10 "Free Up Space makes it cloud-only" status_is $C/Photos/photo-1.jpg cloud-only
pinned_is $C/Photos/photo-1.jpg 0 && pass "and unpins it" || fail "and unpins it"
eventually 5 "GNOME Files badges it cloud-only again" bash -c "grep 'repaint .*/photo-1.jpg' $log | tail -1 | grep -q emblem-fetchmount-cloud-only"

echo "== online-only document (#22)"
# SFTP has no Google Docs: a link node added to the database by hand.
# Paused, since the next listing (every 5 s here) removes it again.
fetchmount pause > /dev/null
eventually 5 "paused for the fake link" info_is paused true
sleep 1   # a listing already running when paused
$S/fake_link.sh Shared "Quarterly Plan" && pass "a Google Docs link file added" || fail "a Google Docs link file added"
# For the next section: added now, as a file manager that has shown Shared
# keeps its listing.
$S/fake_locked.sh Shared "Safe" && pass "a locked folder added" || fail "a locked folder added"
status_is "$C/Shared/Quarterly Plan.gdoc" online && pass "its status is online" || fail "its status is online"
fetchmount status "$C/Shared/Quarterly Plan.gdoc" | grep -q '^online ' && pass "fetchmount status says online" || fail "fetchmount status says online"
go $C/Shared
eventually 10 "GNOME Files in Shared" shown "Quarterly Plan.gdoc"
eventually 10 "GNOME Files badges it as an online-only document" logged 'overlay .*/Quarterly Plan.gdoc emblem-fetchmount-online'
menu "Quarterly Plan.gdoc" > /tmp/menu.txt 2>&1; escape
grep -q "Quarterly Plan.gdoc'\] \[\]$" /tmp/menu.txt && pass "no download, keep or free actions on it" || fail "menu of a link file: $(cat /tmp/menu.txt)"

echo "== locked folder (#158)"
# Nor OneDrive's Personal Vault: a locked folder, shown as a link file,
# added the same way, above.
safe=$C/Shared/Safe.glink
status_is $safe locked && pass "its status is locked" || fail "its status is locked"
fetchmount status $safe | grep -q '^locked ' && pass "fetchmount status says locked" || fail "fetchmount status says locked"
rm -f $safe 2> /dev/null; mv $safe $C/Shared/Other.glink 2> /dev/null
[ -e $safe ] && [ ! -e $C/Shared/Other.glink ] && pass "it can't be deleted or renamed" || fail "it can't be deleted or renamed"
mkdir $C/Shared/Safe 2> /dev/null && fail "nothing can be made with its name" || pass "nothing can be made with its name"
eventually 10 "GNOME Files shows it" shown Safe.glink
eventually 10 "GNOME Files badges it as locked" logged 'overlay .*/Shared/Safe.glink emblem-fetchmount-locked'
menu Safe.glink > /tmp/menu.txt 2>&1; escape
grep -q "Safe.glink'\] \[\]$" /tmp/menu.txt && pass "no download, pin or free actions on it" || fail "menu of a locked folder: $(cat /tmp/menu.txt)"
# Opening it asks the daemon for its address. SFTP has none to give, so the
# user is told; what matters is that GNOME Files doesn't go into it.
timeout 25 busctl --user monitor org.freedesktop.Notifications > /tmp/notify.txt 2>&1 &
monitor=$!
sleep 1
$A select $N "table cell" Safe.glink; sleep 0.3; ydotool key 28:1 28:0 > /dev/null   # Enter
eventually 15 "opening it asks for its address, and says there is none" grep -q "Couldn't open Safe" /tmp/notify.txt
kill $monitor 2> /dev/null
eventually 5 "GNOME Files still shows the folder it is in" shown Safe.glink
fetchmount resume > /dev/null
eventually 15 "resuming lists the remote, which removes the link" bash -c "! $A has $N 'table cell' 'Quarterly Plan.gdoc'"
eventually 15 "and the locked folder" bash -c "! $A has $N 'table cell' Safe.glink"
go $C/Photos
eventually 10 "back in Photos" shown photo-1.jpg

echo "== tray: pause"
eventually 5 "tray idle" icon_is idle
$T click "Pause Syncing"
eventually 5 "Pause Syncing pauses the daemon" info_is paused true
eventually 5 "tray shows paused" icon_is paused
eventually 5 "menu offers Resume Syncing" menu_has "Resume Syncing"
menu_has "Sync Now" && fail "Sync Now hidden while paused" || pass "Sync Now hidden while paused"
echo "paused edit" >> $C/Photos/photo-1.jpg
sleep 3
info_is "pending ops" 1 && pass "nothing uploads while paused" || fail "nothing uploads while paused: $(fetchmount info | grep pending)"
$T click "Resume Syncing"
eventually 5 "Resume Syncing resumes" info_is paused false
eventually 10 "the paused edit uploads" info_is "pending ops" 0
eventually 5 "tray idle again" icon_is idle

echo "== tray: offline"
sudo $S/offline.sh
fetchmount refresh > /dev/null 2>&1
eventually 20 "tray shows offline" icon_is offline
menu_has "Sync Now" && fail "Sync Now hidden while offline" || pass "Sync Now hidden while offline"

echo "== conflict"
go $C/Shared
eventually 10 "GNOME Files in Shared" logged 'overlay .*/Shared/plan.txt'
cat $C/Shared/plan.txt > /dev/null 2>&1 || true   # offline: fails, fine
sudo $S/online.sh; fetchmount refresh > /dev/null 2>&1
eventually 20 "back online" icon_is idle
cat $C/Shared/plan.txt > /dev/null
sudo $S/offline.sh; fetchmount refresh > /dev/null 2>&1
eventually 20 "offline for the conflict" info_is connectivity offline
echo "my change" >> $C/Shared/plan.txt
sudo -u remote sh -c 'echo "their change" >> /home/remote/data/Shared/plan.txt'
sudo $S/online.sh; fetchmount refresh > /dev/null 2>&1
eventually 30 "the daemon finds the conflict" info_is conflicts 1
eventually 10 "tray asks for attention" icon_is attention
eventually 10 "menu offers Resolve Conflicts (1)…" menu_has "Resolve Conflicts (1)…"
eventually 10 "GNOME Files badges it as a conflict" logged 'repaint .*/Shared/plan.txt emblem-fetchmount-conflict'
eventually 15 "the conflict copy appears in GNOME Files" $A has $N "table cell" "plan (conflict…*"
menu plan.txt > /tmp/menu.txt 2>&1; escape
grep -q "'Resolve Conflict > Keep Both'" /tmp/menu.txt && pass "the menu offers the conflict's choices" || fail "the menu offers the conflict's choices: $(cat /tmp/menu.txt)"
$T click "Resolve Conflicts (1)…"
eventually 10 "the conflict window opens" $A has fetchmount-tray button "Keep Both"
eventually 5 "it names the file relative to the folder" $A has fetchmount-tray label "Shared/plan.txt · work…*"
$A do fetchmount-tray button "Keep Both"
eventually 15 "Keep Both resolves it" info_is conflicts 0
eventually 10 "tray idle after resolving" icon_is idle
copy=$(ls $C/Shared/plan\ \(conflict*.txt 2> /dev/null | head -1)
if grep -q "their change" $C/Shared/plan.txt && [ -n "$copy" ] && grep -q "my change" "$copy"; then
  pass "both versions kept"
else
  fail "both versions kept: $(ls $C/Shared)"
fi

echo "== top-level folder: the profile's state (#62)"
# The folder's emblem as the file manager last asked for or repainted it.
root_emblem_is() { grep -E "(overlay|repaint) \"?$C\"? " "$log" | tail -1 | grep -q -- "emblem-fetchmount-folder-$1"; }
# The file manager shows the home folder, so the top-level folder is an
# item in it. Restarted there: after the conflict window, keys typed into
# the location bar can land in another window.
$S/apps.sh "$HOME" > /dev/null
eventually 10 "GNOME Files badges the top-level folder as synced" root_emblem_is synced
fetchmount pause > /dev/null
eventually 10 "paused: GNOME Files repaints the folder" root_emblem_is paused
fetchmount resume > /dev/null
eventually 10 "resumed: synced again" root_emblem_is synced
sudo $S/offline.sh; fetchmount refresh > /dev/null 2>&1
eventually 20 "offline: GNOME Files repaints the folder" root_emblem_is offline
sudo $S/online.sh; fetchmount refresh > /dev/null 2>&1
eventually 20 "back online: synced again" root_emblem_is synced
echo "== top-level folder: icon from the theme (#65)"
icon_meta() { gio info -a metadata::custom-icon-name "$C" 2> /dev/null | awk '/custom-icon-name:/ {print $2}'; }
icon_is() { [ "$(icon_meta)" = "$1" ]; }
# A fresh start: no icon of ours or the user's.
gio set -t unset "$C" metadata::custom-icon-name 2> /dev/null || true
gio set -t unset "$C" metadata::fetchmount-icon 2> /dev/null || true
# GNOME Files shows the home folder (restarted there), so the top-level
# folder is an item in it.
$S/apps.sh "$HOME" > /dev/null
# The profile is SFTP (no branded name) and Adwaita has only folder-remote.
eventually 10 "GNOME Files sets the folder's icon from the theme (folder-remote)" icon_is folder-remote
eventually 5 "and records it as ours" bash -c "gio info -a metadata::fetchmount-icon $C | grep -q 'fetchmount-icon: folder-remote'"
gio set "$C" metadata::custom-icon-name folder-music
$S/apps.sh "$HOME" > /dev/null
sleep 3
icon_is folder-music && pass "an icon the user set is kept" || fail "an icon the user set is kept: $(icon_meta)"
gio set -t unset "$C" metadata::custom-icon-name
$S/apps.sh "$HOME" > /dev/null
eventually 10 "once the user's icon is removed, ours is set again" icon_is folder-remote
# The icon theme changes while the folder is shown (#84): GNOME Files
# doesn't ask the extension about it again by itself. A user theme with
# folder-cloud, which fetchmount prefers to folder-remote.
th=~/.local/share/icons/fetchmount-test
mkdir -p $th/scalable/places
printf '[Icon Theme]\nName=fetchmount-test\nInherits=Adwaita\nDirectories=scalable/places\n\n[scalable/places]\nSize=64\nMinSize=8\nMaxSize=512\nType=Scalable\n' > $th/index.theme
cp /usr/share/icons/hicolor/scalable/apps/fetchmount.svg $th/scalable/places/folder-cloud.svg
gsettings set org.gnome.desktop.interface icon-theme fetchmount-test
eventually 10 "the icon theme changes: GNOME Files sets the new theme's icon (folder-cloud)" icon_is folder-cloud
gsettings set org.gnome.desktop.interface icon-theme Adwaita
eventually 10 "and back (folder-remote)" icon_is folder-remote
rm -rf $th

echo "== Reset Folder Icon (#66)"
gio set "$C" metadata::custom-icon-name folder-music
$S/apps.sh "$HOME" > /dev/null
sleep 3
icon_is folder-music && pass "the user's icon is set" || fail "the user's icon is set: $(icon_meta)"
before=$(wc -l < "$log")
fetchmount folder-icon reset work > /dev/null && pass "fetchmount folder-icon reset" || fail "fetchmount folder-icon reset"
# The CLI clears the icon and the daemon repaints the folder: GNOME Files
# sets ours again, without a restart.
eventually 10 "GNOME Files sets the theme's icon again" icon_is folder-remote
eventually 5 "and records it as ours" bash -c "gio info -a metadata::fetchmount-icon $C | grep -q 'fetchmount-icon: folder-remote'"
# GNOME Files keeps the folder's metadata until an event in its parent's
# watch; the daemon raises one, so the icon is shown without a reload
# (#84; screenshots in the PR).
eventually 5 "the daemon makes GNOME Files read the folder again" bash -c "tail -n +$((before + 1)) $log | grep -q 'folder shown again work'"

echo
# The report for bug reports, and its window (#94).
$S/diagnostics.sh || failed=1

if ((failed)); then echo "SCENARIO FAILED"; exit 1; fi
echo "SCENARIO PASSED"
