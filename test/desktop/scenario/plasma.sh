#!/bin/bash
# M3a on Plasma (PLAN.md §14, exit criteria: badges update live in Dolphin;
# the tray shows status and conflicts). Run as vagrant in the plasma VM:
#   vagrant ssh plasma -c /vagrant/scenario/plasma.sh
# Exits non-zero if any check fails. Screenshots are taken from the host
# (shot.sh); this script only drives and checks.
set -uo pipefail
S=/vagrant/scenario
A="insession python3 $S/atspi.py"
T="insession python3 $S/traymenu.py"
export XDG_RUNTIME_DIR=/run/user/1000 YDOTOOL_SOCKET=/run/ydotoold.sock
C=~/Cloud
log=~/logs/dolphin.log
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
key() { ydotool key "$@" > /dev/null; }
escape() { key 1:1 1:0; }
# up <n>, then Enter: in a context menu, Up wraps to the last entry,
# Properties; our actions sit just above it, in order.
choose_up() { for _ in $(seq "$1"); do key 103:1 103:0; sleep 0.2; done; key 28:1 28:0; }
pinned_is() { [ "$(getfattr --only-values -n user.fetchmount.pinned "$1" 2> /dev/null)" = "$2" ]; }
daemon_log() { journalctl --user -u fetchmountd@work --no-pager -o cat --since "$1"; }

echo "== setup"
escape
$S/reset.sh || { echo "reset failed"; exit 1; }
# Which build each component is, now that the daemon has just started.
$S/components.sh || failed=1
# A real PDF, for the Ghostscript thumbnailer (#174). Only here, not in the
# fixture: the other scenarios and the README's pictures don't need it.
sudo -u remote gs -q -dBATCH -dNOPAUSE -sDEVICE=pdfwrite -sOutputFile=/home/remote/data/Documents/brochure.pdf \
  -c '/Helvetica 48 selectfont 72 600 moveto (Brochure) show showpage'
fetchmount refresh > /dev/null
eventually 10 "a cloud-only PDF" status_is $C/Documents/brochure.pdf cloud-only
# Before Dolphin starts: its thumbnailer can run before the checks below
# see Dolphin on the accessibility bus.
start=$(date '+%Y-%m-%d %H:%M:%S')
$S/apps.sh $C/Photos > /dev/null
eventually 15 "tray item registered" $T info
eventually 15 "Dolphin on the accessibility bus" $A has dolphin "list item" photo-1.jpg

echo "== badges"
eventually 10 "cloud-only badges on every photo" bash -c "[ \$(grep -c 'overlay \".*/photo-.*emblem-fetchmount-cloud-only' $log) -ge 6 ]"
sleep 3   # give the thumbnailer its chance
eventually 5 "thumbnailer refused (no_hydrate)" bash -c "journalctl --user -u fetchmountd@work -o cat --since '$start' | grep -q 'no_hydrate.*thumbnail.so'"
for i in 1 2 3 4 5 6; do status_is $C/Photos/photo-$i.jpg cloud-only || fail "photo-$i.jpg was downloaded by browsing"; done
pass "browsing downloads nothing"
# archive.bin's name doesn't settle its type. Before KIO 6.32, KIO's file
# worker reads the content of such files on a FUSE mount, unless the mount
# is listed in network_mounts (#127), which reset.sh cleared.
grep -qxF "NfsPaths=$C/" ~/.config/network_mounts && pass "the mount is listed in network_mounts" || fail "the mount is listed in network_mounts: $(cat ~/.config/network_mounts 2>&1)"
go() { key 29:1 38:1 38:0 29:0; sleep 0.3; ydotool type "$1" > /dev/null; key 28:1 28:0; }   # Ctrl+L: the location bar
go $C/Documents
eventually 10 "Dolphin in Documents" $A has dolphin "list item" archive.bin
sleep 3
# The PDF's preview is made by gs, started by the thumbnail worker (#174).
eventually 10 "the thumbnailer's gs refused (no_hydrate)" bash -c "journalctl --user -u fetchmountd@work -o cat --since '$start' | grep -q 'no_hydrate.*program=\"gs '"
for f in archive.bin brochure.pdf budget.csv notes.txt report.md; do status_is $C/Documents/$f cloud-only || fail "$f was downloaded by browsing"; done
pass "browsing Documents downloads nothing (KIO $(rpm -q --qf '%{VERSION}' kf6-kio-core 2> /dev/null))"
gs -q -dBATCH -dNOPAUSE -sDEVICE=nullpage $C/Documents/brochure.pdf > /dev/null 2>&1
status_is $C/Documents/brochure.pdf local && pass "gs run by the user downloads the PDF" || fail "gs run by the user downloads the PDF"
escape
go $C/Photos
eventually 10 "back in Photos" $A has dolphin "list item" photo-1.jpg
escape

echo "== live badges"
cat $C/Photos/photo-1.jpg > /dev/null
eventually 5 "download repaints the badge as local" logged 'repaint ".*/photo-1.jpg" "emblem-fetchmount-local"'
cat $C/Photos/photo-2.jpg > /dev/null
echo "edit" >> $C/Photos/photo-2.jpg
eventually 5 "local edit repaints as pending-upload" logged 'repaint ".*/photo-2.jpg" "emblem-fetchmount-pending-upload"'
eventually 10 "upload repaints back to local" bash -c "grep 'repaint \".*/photo-2.jpg\"' $log | tail -1 | grep -q emblem-fetchmount-local"

echo "== remote changes reach Dolphin (inotify events from the mount, and KDirNotify)"
sudo -u remote cp /home/remote/data/Photos/photo-6.jpg /home/remote/data/Photos/photo-7.jpg
fetchmount refresh > /dev/null
eventually 15 "a remote addition appears" $A has dolphin "list item" photo-7.jpg
sudo -u remote rm /home/remote/data/Photos/photo-7.jpg
fetchmount refresh > /dev/null
eventually 15 "a remote deletion disappears" bash -c "! $A has dolphin 'list item' photo-7.jpg"

echo "== context menu"
before=$(wc -l < "$log")
$S/context_menu.sh photo-4.jpg > /tmp/menu.txt 2>&1
grep -q '"Download Now", "Pin")' /tmp/menu.txt && pass "Download Now and Pin offered on a cloud-only file" || fail "menu of a cloud-only file: $(cat /tmp/menu.txt)"
status_is $C/Photos/photo-4.jpg cloud-only && pass "opening the menu downloads nothing" || fail "opening the menu downloads nothing"
choose_up 3   # Download Now
eventually 10 "Download Now downloads it" status_is $C/Photos/photo-4.jpg local

echo "== pin and free (M7a)"
$S/context_menu.sh photo-1.jpg > /tmp/menu.txt 2>&1
grep -q '"Pin", "Free Up Space")' /tmp/menu.txt && pass "a local file offers Pin and Free Up Space" || fail "menu of a local file: $(cat /tmp/menu.txt)"
choose_up 3   # Pin
eventually 10 "Pin makes it pinned" status_is $C/Photos/photo-1.jpg pinned
eventually 5 "Dolphin badges it as pinned" logged 'repaint ".*/photo-1.jpg" "emblem-fetchmount-pinned"'
$S/context_menu.sh photo-1.jpg > /tmp/menu.txt 2>&1
grep -q '"Unpin"' /tmp/menu.txt && pass "a pinned file offers Unpin" || fail "menu of a pinned file: $(cat /tmp/menu.txt)"
choose_up 2   # Free Up Space
eventually 10 "Free Up Space makes it cloud-only" status_is $C/Photos/photo-1.jpg cloud-only
pinned_is $C/Photos/photo-1.jpg 0 && pass "and unpins it" || fail "and unpins it"
eventually 5 "Dolphin badges it cloud-only again" bash -c "grep 'repaint \".*/photo-1.jpg\"' $log | tail -1 | grep -q emblem-fetchmount-cloud-only"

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
eventually 10 "Dolphin badges it as an online-only document" logged 'overlay ".*/Quarterly Plan.gdoc" "emblem-fetchmount-online"'
$S/context_menu.sh "Quarterly Plan.gdoc" > /tmp/menu.txt 2>&1; escape
grep -q 'Quarterly Plan.gdoc") QList()' /tmp/menu.txt && pass "no download, keep or free actions on it" || fail "menu of a link file: $(cat /tmp/menu.txt)"

echo "== locked folder (#158)"
# Nor OneDrive's Personal Vault: a locked folder, shown as a link file,
# added the same way, above.
safe=$C/Shared/Safe.glink
status_is $safe locked && pass "its status is locked" || fail "its status is locked"
fetchmount status $safe | grep -q '^locked ' && pass "fetchmount status says locked" || fail "fetchmount status says locked"
rm -f $safe 2> /dev/null; mv $safe $C/Shared/Other.glink 2> /dev/null
[ -e $safe ] && [ ! -e $C/Shared/Other.glink ] && pass "it can't be deleted or renamed" || fail "it can't be deleted or renamed"
mkdir $C/Shared/Safe 2> /dev/null && fail "nothing can be made with its name" || pass "nothing can be made with its name"
eventually 10 "Dolphin shows it" $A has dolphin "list item" Safe.glink
eventually 10 "Dolphin badges it as locked" logged 'overlay ".*/Shared/Safe.glink" "emblem-fetchmount-locked"'
$S/context_menu.sh Safe.glink > /tmp/menu.txt 2>&1; escape
grep -q 'Safe.glink") QList()' /tmp/menu.txt && pass "no download, pin or free actions on it" || fail "menu of a locked folder: $(cat /tmp/menu.txt)"
# Opening it asks the daemon for its address. SFTP has none to give, so the
# user is told; what matters is that Dolphin doesn't go into it.
timeout 25 busctl --user monitor org.freedesktop.Notifications > /tmp/notify.txt 2>&1 &
monitor=$!
sleep 1
$A select dolphin "list item" Safe.glink; sleep 0.3; ydotool key 28:1 28:0 > /dev/null   # Enter
eventually 15 "opening it asks for its address, and says there is none" grep -q "Couldn't open Safe" /tmp/notify.txt
kill $monitor 2> /dev/null
eventually 5 "Dolphin still shows the folder it is in" $A has dolphin "list item" Safe.glink
fetchmount resume > /dev/null
eventually 15 "resuming lists the remote, which removes the link" bash -c "! $A has dolphin 'list item' 'Quarterly Plan.gdoc'"
eventually 15 "and the locked folder" bash -c "! $A has dolphin 'list item' Safe.glink"
go $C/Photos
eventually 10 "back in Photos" $A has dolphin "list item" photo-1.jpg
escape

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
# Dolphin shows Shared, so it has asked about plan.txt and repaints it.
go $C/Shared
eventually 10 "Dolphin in Shared" logged 'overlay ".*/Shared/plan.txt"'
escape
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
eventually 10 "Dolphin badges it as a conflict" logged 'repaint ".*/Shared/plan.txt" "emblem-fetchmount-conflict"'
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
eventually 10 "Dolphin badges the top-level folder as synced" root_emblem_is synced
fetchmount pause > /dev/null
eventually 10 "paused: Dolphin repaints the folder" root_emblem_is paused
fetchmount resume > /dev/null
eventually 10 "resumed: synced again" root_emblem_is synced
sudo $S/offline.sh; fetchmount refresh > /dev/null 2>&1
eventually 20 "offline: Dolphin repaints the folder" root_emblem_is offline
sudo $S/online.sh; fetchmount refresh > /dev/null 2>&1
eventually 20 "back online: synced again" root_emblem_is synced

echo "== top-level folder: icon from KDE's theme (#64)"
# The icon of Dolphin's item for the folder, as our plugin logs it when the
# item's menu opens: AT-SPI doesn't expose item icons.
root_icon_is() {
  local before; before=$(wc -l < "$log")
  # (No actions are offered with the daemon stopped: only the icons line.)
  $S/context_menu.sh Cloud > /dev/null 2>&1; escape
  tail -n +"$((before + 1))" "$log" | grep "fetchmount.dolphin: icons" | tail -1 | grep -qF "\"$C=$1\""
}
dir_icon_is() { grep -qx "Icon=$1" $C/.directory; }
remote_has_no_directory() { sudo test ! -e /home/remote/data/.directory; }
set_theme() { kwriteconfig6 --file kdeglobals --group Icons --key Theme "$1"; }
# The mount is listed in network_mounts (#127), so KIO treats it as remote
# storage and doesn't read its .directory: Dolphin shows the plain folder
# icon, mounted or not, as KIO 6.32 and later do for any FUSE mount while
# mounted (#82). The checks below look at .directory itself.
eventually 10 "Dolphin shows the plain folder icon (network_mounts, #82)" root_icon_is inode-directory
# The profile is SFTP (no branded name): Breeze has folder-cloud.
eventually 10 "the folder's icon is Breeze's folder-cloud" dir_icon_is folder-cloud
{ echo "mine" >> $C/.directory; } 2> /dev/null && fail "the root's .directory is read-only" || pass "the root's .directory is read-only"
fetchmount refresh > /dev/null
remote_has_no_directory && pass "the root's .directory isn't uploaded" || fail "the root's .directory isn't uploaded"
set_theme Adwaita   # only folder-remote
eventually 10 "a theme change rewrites it (Adwaita: folder-remote)" dir_icon_is folder-remote
set_theme breeze
eventually 10 "back to Breeze: folder-cloud" dir_icon_is folder-cloud
# The file is real, underneath the mount: it stays while the daemon is
# stopped (Dolphin still shows the plain icon: network_mounts is by path).
systemctl --user stop fetchmountd@work
eventually 10 "the daemon stopped" bash -c "! mountpoint -q $C"
dir_icon_is folder-cloud && pass "daemon stopped: the file is still there" || fail "daemon stopped: the file is still there: $(grep Icon= $C/.directory)"
# An icon the user set (while stopped: the file is read-only in the mount)
# is kept.
printf '[Desktop Entry]\nIcon=folder-red\n' > $C/.directory
systemctl --user start fetchmountd@work
eventually 10 "the daemon started" bash -c "mountpoint -q $C"
set_theme Adwaita
sleep 3
dir_icon_is folder-red && pass "an icon the user set is kept" || fail "an icon the user set is kept: $(grep Icon= $C/.directory)"
set_theme breeze
# Back to ours, for the next run.
systemctl --user stop fetchmountd@work
rm -f $C/.directory
systemctl --user start fetchmountd@work
kwriteconfig6 --file kdeglobals --group Icons --key Theme --delete
eventually 10 "the daemon started" bash -c "mountpoint -q $C"

echo "== Reset Folder Icon (#66)"
user_icon() {
  systemctl --user stop fetchmountd@work
  eventually 10 "the daemon stopped" bash -c "! mountpoint -q $C"
  printf '[Desktop Entry]\nIcon=folder-red\n' > $C/.directory
}
user_icon
fetchmount folder-icon reset work > /dev/null && pass "reset with the daemon stopped" || fail "reset with the daemon stopped"
dir_icon_is folder-cloud && pass "it writes ours over the user's" || fail "it writes ours over the user's: $(grep Icon= $C/.directory)"
user_icon
systemctl --user start fetchmountd@work
eventually 10 "the daemon started" bash -c "mountpoint -q $C"
dir_icon_is folder-red && pass "the user's icon is there" || fail "the user's icon is there: $(grep Icon= $C/.directory)"
fetchmount folder-icon reset work > /dev/null && pass "reset with the daemon running" || fail "reset with the daemon running"
eventually 5 "it writes ours through the daemon" dir_icon_is folder-cloud
# From the app window: the row's menu, chosen with the keys as window.sh
# does (Qt doesn't put the open menu on the accessibility bus). From the
# bottom, wrapping: Remove…, Edit Connection…, Reset Folder Icon.
user_icon
systemctl --user start fetchmountd@work
eventually 10 "the daemon started" bash -c "mountpoint -q $C"
$T activate
eventually 10 "the app window opens" $A has fetchmount-tray label work
reset_from_window() {
  key 42:1 42:0
  $A do fetchmount-tray button "More actions for work" || return 1
  sleep 1
  choose_up 3
  for _ in $(seq 10); do dir_icon_is folder-cloud && return 0; sleep 0.3; done
  escape
  return 1
}
eventually 20 "Reset Folder Icon in the app window writes ours" reset_from_window

echo "== the folder in KDE's Places (#87)"
place_is() { [ "$(python3 $S/places.py show "$1")" = "$2" ]; }
no_place() { ! python3 $S/places.py show "$1"; }
restart_daemon() {
  systemctl --user restart fetchmountd@work
  eventually 10 "the daemon restarted" bash -c "mountpoint -q $C"
}
# reset.sh started the profile afresh: its entry was added then.
eventually 10 "the profile's folder is in Places, with its icon" place_is work "work | $C | folder-cloud"
$S/apps.sh $C > /dev/null
eventually 15 "Dolphin's Places panel shows it" $A has dolphin "list item" work
set_theme Adwaita
eventually 10 "a theme change changes its icon (Adwaita: folder-remote)" place_is work "work | $C | folder-remote"
set_theme breeze
eventually 10 "back to Breeze: folder-cloud" place_is work "work | $C | folder-cloud"
# The user renames it and gives it an icon of their own (what Dolphin's
# Edit dialog writes).
python3 $S/places.py edit work "My Cloud" folder-red
restart_daemon
set_theme Adwaita
sleep 3
place_is work "My Cloud | $C | folder-red" && pass "the user's name and icon are kept" || fail "the user's name and icon are kept: $(python3 $S/places.py show work)"
set_theme breeze
# The user removes it.
python3 $S/places.py delete work
restart_daemon
sleep 3
no_place work && pass "an entry the user removed isn't added again" || fail "an entry the user removed isn't added again"
# A profile set up, then removed.
# Its daemon lists it in network_mounts too, and profile remove takes it
# out again (#140), leaving the work profile's entry.
nfs_paths_are() { grep -qxF "NfsPaths=$1" ~/.config/network_mounts; }
fetchmount init places --local ~/PlacesTest --remote srv:data --no-check > /dev/null 2>&1
eventually 15 "a new profile's folder is added" place_is places "places | $HOME/PlacesTest | folder-cloud"
eventually 15 "a new profile's folder is listed in network_mounts" nfs_paths_are "$C/, $HOME/PlacesTest/"
fetchmount profile remove places --delete-files --yes > /dev/null 2>&1
no_place places && pass "removed with the profile" || fail "removed with the profile"
nfs_paths_are "$C/" && pass "taken out of network_mounts with the profile" || fail "taken out of network_mounts with the profile: $(cat ~/.config/network_mounts 2>&1)"
kwriteconfig6 --file kdeglobals --group Icons --key Theme --delete

echo
# The report for bug reports, and its window (#94).
$S/diagnostics.sh || failed=1

if ((failed)); then echo "SCENARIO FAILED"; exit 1; fi
echo "SCENARIO PASSED"
