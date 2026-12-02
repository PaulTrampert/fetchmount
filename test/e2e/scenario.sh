#!/bin/bash
# End-to-end scenario steps (M0 + M1), run inside the client VM as `vagrant`:
#
#   scenario.sh <phase>
#
# run.sh calls the phases in order and changes the network link (and the
# server) between them. Each phase prints PASS/FAIL lines and exits
# non-zero on any failure.
set -uo pipefail

PROFILE=e2e
MNT=~/Cloud
UNIT=cloudfsd@$PROFILE
WORK=~/e2e-work
HYDRATE_TIMEOUT=10
PROBE_TIMEOUT=3
UPLOAD_DELAY=1
SERVER_IP=${SERVER_IP:-192.168.77.10}
IFACE=enp0s8 # the internal network shared with the server
mkdir -p "$WORK"

fails=0
pass() { printf 'PASS  %s\n' "$*"; }
fail() { printf 'FAIL  %s\n' "$*"; fails=$((fails + 1)); }
check() { # check <description> <command...>
  local desc=$1; shift
  if "$@"; then pass "$desc"; else fail "$desc"; fi
}
finish() {
  echo "-- $phase: $fails failure(s)"
  [ "$fails" -eq 0 ]
  exit
}
now() { date +%s.%N; }
elapsed() { awk -v a="$(now)" -v b="$1" 'BEGIN { printf "%.2f", a - b }'; }
lt() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a < b) }'; }

status_of() { cloudfs status "$MNT/$1" 2>/dev/null | awk '{print $1}'; }
connectivity() { getfattr -n user.cloudfs.connectivity --only-values "$MNT" 2>/dev/null; }
sha_ok() { # sha_ok <relpath>: content matches the server manifest
  local want got
  want=$(awk -v p="$1" '{h=$1; sub(/^[^ ]+  /, ""); if ($0 == p) print h}' "$WORK/manifest.sha256")
  got=$(sha256sum < "$MNT/$1" | cut -d' ' -f1)
  [ -n "$want" ] && [ "$want" = "$got" ]
}
mounted() { findmnt -n -o FSTYPE "$MNT" | grep -qx 'fuse.cloudfs'; }
# restarted <old-pid>: a new daemon is running and has mounted (Type=notify:
# the unit is active only once the mount is up; a dead mount from the old
# process may still be listed until then).
restarted() {
  local npid
  for _ in $(seq 1 60); do
    npid=$(systemctl --user show -p MainPID --value "$UNIT")
    if [ "$npid" != 0 ] && [ "$npid" != "$1" ] &&
      [ "$(systemctl --user show -p ActiveState --value "$UNIT")" = active ] && mounted; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}
wait_mounted() {
  for _ in $(seq 1 60); do mounted && return 0; sleep 0.5; done
  return 1
}
tree_matches() { # every manifest entry exists with the right type and size
  local bad=0 t s p
  while read -r t s p; do
    if [ "$t" = d ]; then
      [ -d "$MNT/$p" ] || { echo "  missing dir: $p"; bad=1; }
    else
      [ "$(stat -c %s "$MNT/$p" 2>/dev/null)" = "$s" ] || { echo "  wrong/missing file: $p"; bad=1; }
    fi
  done < "$WORK/manifest.tree"
  # Work/ is where the write tests make changes; it isn't in the manifest.
  [ "$(find "$MNT" -mindepth 1 -path "$MNT/Work" -prune -o -print | wc -l)" = "$(wc -l < "$WORK/manifest.tree")" ] ||
    { echo "  entry count differs"; bad=1; }
  [ "$bad" = 0 ]
}
first_stub() { # a file that is still cloud-only
  local p
  for p in $(awk '$1 == "f" && $3 ~ /^Projects\// {print $3}' "$WORK/manifest.tree"); do
    [ "$(status_of "$p")" = cloud-only ] && { echo "$p"; return; }
  done
}
# stub_read_fails_within <seconds>: reading a stub fails with EIO in time.
stub_read_fails_within() {
  local p t0 dt
  p=$(first_stub)
  t0=$(now)
  if cat "$MNT/$p" > /dev/null 2> "$WORK/err"; then
    echo "  read of stub $p succeeded while the remote is down"; return 1
  fi
  dt=$(elapsed "$t0")
  echo "  $p: $(cat "$WORK/err") after ${dt}s"
  grep -q 'Input/output error' "$WORK/err" && lt "$dt" "$1"
}
# wait_conn <state> <seconds>: the monitor reaches state in time.
wait_conn() {
  local t0 c
  t0=$(now)
  while lt "$(elapsed "$t0")" "$2"; do
    c=$(connectivity)
    [ "$c" = "$1" ] && { echo "  connectivity $1 after $(elapsed "$t0")s"; return 0; }
    sleep 0.2
  done
  echo "  connectivity still $(connectivity) after ${2}s"
  return 1
}

# The server, as seen from the client (over SFTP's SSH, not the mount).
remote() { ssh -q -i ~/.ssh/e2e_key -o BatchMode=yes -o ConnectTimeout=5 "remote@$SERVER_IP" "$@"; }
remote_is() { # remote_is <relpath> <content>
  [ "$(remote cat "data/$1" 2>/dev/null)" = "$2" ]
}
remote_gone() { ! remote test -e "data/$1"; }
# eventually <seconds> <command...>: retry until it succeeds.
eventually() {
  local t0=$(now) limit=$1; shift
  while ! "$@" 2> /dev/null; do
    lt "$(elapsed "$t0")" "$limit" || return 1
    sleep 0.5
  done
}
# work_tree <root>: listing of Work/ (type, file size, path) under root.
# Directory sizes differ between filesystems, so they aren't listed.
WORK_FIND="find . -mindepth 1 \\( -type d -printf 'd - %P\\n' \\) -o -printf '%y %s %P\\n'"
work_tree() { (cd "$1/Work" && eval "$WORK_FIND" | sort -k3); }
remote_work_tree() { remote "cd data/Work && $WORK_FIND | sort -k3"; }
# work_trees_match: recomputed on every call, so `eventually` can retry it.
work_trees_match() { cmp -s <(work_tree "$MNT") <(remote_work_tree); }

# fault_checks <first-read-budget> <name>: R8 while the remote can't be
# reached. Also writes Work/fault-<name>.txt, which must reach the remote
# once it is back.
fault_checks() {
  check "first stub read fails with EIO within ${1}s" stub_read_fails_within "$1"
  check "monitor reports offline" wait_conn offline $((PROBE_TIMEOUT + 5))
  check "later stub reads fail at once (< 1s)" stub_read_fails_within 1
  check "and again (< 1s)" stub_read_fails_within 1
  check "hydrated files are still readable" sha_ok Documents/notes.md
  local t0=$(now)
  check "writes still work" sh -c "printf 'fault-%s\n' '$2' > '$MNT/Work/fault-$2.txt'"
  check "write was local-speed ($(elapsed "$t0")s)" lt "$(elapsed "$t0")" 1
  check "listing is still fast" sh -c "ls -R '$MNT' > /dev/null"
}
# recovered_checks <fault>: after the fault is cleared.
recovered_checks() {
  check "monitor reports online again" wait_conn online 45
  local p
  p=$(first_stub)
  check "first stub read after recovery succeeds (no retry)" sha_ok "$p"
  check "the write made during the fault reaches the remote" \
    eventually 30 remote_is "Work/fault-$1.txt" "fault-$1"
}

phase=${1:?phase}
echo "== phase: $phase"
case $phase in

fuse-tests)
  # The FUSE frontend's mount tests (go test -tags fuse), against an in-memory remote.
  cd "$WORK" && /opt/cloudfs/bin/fuse.test -test.v -test.count=1 2>&1 | grep -E '^(=== RUN|--- |PASS|FAIL|ok)'
  check "go FUSE mount tests" test "${PIPESTATUS[0]}" = 0
  ;;

setup)
  scp -q -i ~/.ssh/e2e_key -o StrictHostKeyChecking=accept-new \
    "remote@$SERVER_IP:manifest.sha256" "remote@$SERVER_IP:manifest.tree" "$WORK/"
  check "fetched server manifest ($(wc -l < "$WORK/manifest.sha256") files)" test -s "$WORK/manifest.sha256"
  systemctl --user stop "$UNIT" 2> /dev/null
  fusermount3 -uz "$MNT" 2> /dev/null
  rm -rf ~/.config/cloudfs ~/.local/state/cloudfs "$MNT"
  check "cloudfs init" cloudfs init "$PROFILE" --local "$MNT" --remote srv:data
  cat >> ~/.config/cloudfs/config.toml <<EOF
hydrate_timeout = "${HYDRATE_TIMEOUT}s"
probe_timeout = "${PROBE_TIMEOUT}s"
upload_delay = "${UPLOAD_DELAY}s"
EOF
  systemctl --user daemon-reload
  check "daemon starts (Type=notify)" systemctl --user start "$UNIT"
  check "mounted as fuse.cloudfs" mounted
  ;;

online)
  t0=$(now)
  check "tree (types, sizes, count) matches the server" tree_matches
  echo "  first full traversal took $(elapsed "$t0")s"
  ls -R "$MNT" > "$WORK/ls-R.online"
  check "ls -R works ($(wc -l < "$WORK/ls-R.online") lines)" test -s "$WORK/ls-R.online"
  check "files start cloud-only" test "$(status_of hello.txt)" = cloud-only
  check "stubs use no disk blocks (du < 1 MiB)" test "$(du -sk "$MNT" | cut -f1)" -lt 1024
  check "getfattr shows the status xattr" \
    sh -c "getfattr -n user.cloudfs.status --only-values '$MNT/Media/big.bin' | grep -qx cloud-only"
  check "getfattr shows connectivity on the root" test "$(connectivity)" = online

  python3 -c "open('$MNT/Documents/notes.md').close()"
  check "open+close does not hydrate" test "$(status_of Documents/notes.md)" = cloud-only

  check "cat on a stub returns the content" \
    test "$(cat "$MNT/hello.txt")" = "Hello from the remote"
  check "hydrated file shows as local" test "$(status_of hello.txt)" = local

  rm -f "$WORK/vim-out"
  vim -es -u NONE -i NONE -c "w! $WORK/vim-out" -c 'qa!' "$MNT/Documents/notes.md" < /dev/null
  check "vim opens a stub with the real content" \
    cmp -s "$WORK/vim-out" <(printf '# Notes\n\nline one\nline two\n')

  rm -rf ~/viewer-out
  # Headless VM: xdg-open only consults .desktop handlers when a display is
  # set, so pretend there is one. MIME detection and handler lookup are real.
  DISPLAY=:e2e xdg-open "$MNT/Documents/Plans/2027 plan.txt" > "$WORK/xdg.log" 2>&1
  check "xdg-open launches the handler with the real content" \
    cmp -s ~/viewer-out/"2027 plan.txt" <(printf 'Plan for 2027:\n- ship cloud-fs\n')
  check "unicode name hydrates" sha_ok "Documents/Ünïcödé — file.txt"

  t0=$(now)
  check "64 MiB file hydrates with the right sha256" sha_ok Media/big.bin
  echo "  big.bin: $(elapsed "$t0")s"
  check "du now counts the hydrated content" test "$(du -sk "$MNT" | cut -f1)" -gt 60000
  check "other files are still cloud-only" test "$(status_of Projects/p01/src/file01.go)" = cloud-only
  ;;

writes)
  W=$MNT/Work
  printf 'created on the client\n' > "$W/new.txt"
  check "new file reads back" test "$(cat "$W/new.txt")" = "created on the client"
  check "new file is pending upload" test "$(status_of Work/new.txt)" = pending-upload
  mkdir -p "$W/newdir/sub"
  printf 'nested\n' > "$W/newdir/sub/nested.txt"
  printf 'appended\n' >> "$W/append-me.txt"
  # vim's real save sequence (backup rename, write, delete backup; swap file).
  vim -es -u NONE -i NONE -c '%s/original/edited by vim/' -c 'wq' "$W/vim-me.txt" < /dev/null
  # gedit-style atomic save: hidden temporary renamed over the file.
  printf 'saved atomically\n' > "$W/.goutputstream-E2E1"
  mv "$W/.goutputstream-E2E1" "$W/gedit-me.txt"
  mv "$W/rename-me.txt" "$W/newdir/renamed.txt"
  rm "$W/delete-me.txt"
  dd if=/dev/urandom of="$W/upload.bin" bs=1M count=16 status=none

  check "new file reaches the remote" eventually 30 remote_is Work/new.txt "created on the client"
  check "new directories and nested file reach the remote" \
    eventually 30 remote_is Work/newdir/sub/nested.txt "nested"
  check "append to a stub reaches the remote" \
    eventually 30 remote_is Work/append-me.txt "$(printf 'original append-me\nappended')"
  check "vim edit reaches the remote" eventually 30 remote_is Work/vim-me.txt "edited by vim vim-me"
  check "atomic save reaches the remote" eventually 30 remote_is Work/gedit-me.txt "saved atomically"
  check "rename reaches the remote" eventually 30 remote_is Work/newdir/renamed.txt "original rename-me"
  check "old name is gone on the remote" eventually 30 remote_gone Work/rename-me.txt
  check "delete reaches the remote" eventually 30 remote_gone Work/delete-me.txt
  check "16 MiB upload has the right content" \
    eventually 30 sh -c "[ \"\$(sha256sum < '$W/upload.bin' | cut -d' ' -f1)\" = \"\$(ssh -q -i ~/.ssh/e2e_key remote@$SERVER_IP sha256sum data/Work/upload.bin | cut -d' ' -f1)\" ]"
  check "editor temporaries never reach the remote" \
    test -z "$(remote "find data -name '*.swp' -o -name '*~' -o -name 4913 -o -name '.goutputstream-*'")"
  check "synced files show as local" eventually 10 test "$(status_of Work/vim-me.txt)" = local
  check "remote Work/ matches local Work/" eventually 10 work_trees_match
  ls -R "$MNT" > "$WORK/ls-R.online" # the baseline for the offline listing
  ;;

offline)
  # §8.9 case 2: the link is down, and the daemon's SFTP connection with it.
  check "client cannot reach the server" sh -c "! timeout 3 bash -c '</dev/tcp/$SERVER_IP/22' 2>/dev/null"
  t0=$(now)
  ls -R "$MNT" > "$WORK/ls-R.offline"
  dt=$(elapsed "$t0")
  check "ls -R offline matches online listing (${dt}s)" cmp -s "$WORK/ls-R.online" "$WORK/ls-R.offline"
  check "ls -R offline is fast" lt "$dt" 2
  check "tree still matches offline" tree_matches
  check "hydrated small file readable offline" sha_ok hello.txt
  check "hydrated 64 MiB file readable offline" sha_ok Media/big.bin
  rm -f "$WORK/vim-out"
  vim -es -u NONE -i NONE -c "w! $WORK/vim-out" -c 'qa!' "$MNT/Documents/notes.md" < /dev/null
  check "vim opens a hydrated file offline" cmp -s "$WORK/vim-out" <(printf '# Notes\n\nline one\nline two\n')
  fault_checks $((PROBE_TIMEOUT + 3)) offline
  check "failed reads leave the file cloud-only" test "$(status_of Projects/p01/src/file01.go)" = cloud-only

  # Edit offline (M1 exit criterion): all local, all queued.
  W=$MNT/Work
  t0=$(now)
  printf 'written offline\n' > "$W/offline-new.txt"
  printf 'overwritten offline\n' > "$W/overwrite-offline.txt" # a stub: no download needed
  vim -es -u NONE -i NONE -c '%s/edited by vim/edited offline/' -c 'wq' "$W/vim-me.txt" < /dev/null
  mkdir "$W/offline-dir"
  mv "$W/newdir/renamed.txt" "$W/offline-dir/moved.txt"
  rm "$W/new.txt"
  echo "  offline edits took $(elapsed "$t0")s"
  check "offline edits were local-speed" lt "$(elapsed "$t0")" 3
  check "offline edits read back" test "$(cat "$W/vim-me.txt")" = "edited offline vim-me"
  check "offline edits are pending upload" test "$(status_of Work/offline-new.txt)" = pending-upload
  work_tree "$MNT" > "$WORK/work-tree.offline"
  ;;

offline-restart)
  # R8 across a daemon restart, and §8.9 case 1: new connections go nowhere.
  t0=$(now)
  check "daemon restarts while offline" systemctl --user restart "$UNIT"
  echo "  restart took $(elapsed "$t0")s"
  check "mounted again" wait_mounted
  check "tree still matches" tree_matches
  check "hydrated file still local" test "$(status_of Media/big.bin)" = local
  check "hydrated file readable after offline restart" sha_ok Documents/notes.md
  check "pending offline edits survived the restart" test "$(status_of Work/offline-new.txt)" = pending-upload
  check "Work/ unchanged by the restart" cmp -s "$WORK/work-tree.offline" <(work_tree "$MNT")
  fault_checks $((PROBE_TIMEOUT + 3)) offline-restart
  ;;

reconnect)
  check "monitor reports online after the cable is back" wait_conn online 15
  p=$(first_stub)
  check "first stub read after reconnect succeeds (no retry)" sha_ok "$p"
  check "hydrated file shows as local" test "$(status_of "$p")" = local
  # Edit offline → reconnect → changes appear on the remote (M1 exit criterion).
  check "offline-created file reaches the remote" eventually 30 remote_is Work/offline-new.txt "written offline"
  check "offline overwrite reaches the remote" eventually 30 remote_is Work/overwrite-offline.txt "overwritten offline"
  check "offline vim edit reaches the remote" eventually 30 remote_is Work/vim-me.txt "edited offline vim-me"
  check "offline move reaches the remote" eventually 30 remote_is Work/offline-dir/moved.txt "original rename-me"
  check "offline delete reaches the remote" eventually 30 remote_gone Work/new.txt
  check "writes made during the outage reach the remote" \
    eventually 30 remote_is Work/fault-offline.txt fault-offline
  check "and after the offline restart" \
    eventually 30 remote_is Work/fault-offline-restart.txt fault-offline-restart
  check "remote Work/ matches local Work/" eventually 10 work_trees_match
  # Hydrate a whole subtree with grep -r (each file downloaded once).
  check "grep -r over a subtree hydrates it" \
    test "$(grep -rh 'project 07' "$MNT/Projects/p07/src" --include='*.go' | wc -l)" = 25
  ;;

nonet)
  # §8.9 case 3: no network at all. The interface goes down and the route
  # with it, so connecting fails at once (no default route to fall back on
  # for this subnet).
  sudo nmcli device disconnect "$IFACE" > /dev/null
  sudo ip route add unreachable 192.168.77.0/24
  check "client has no route to the server" sh -c "! timeout 3 bash -c '</dev/tcp/$SERVER_IP/22' 2>/dev/null"
  fault_checks $((PROBE_TIMEOUT + 3)) nonet
  sudo ip route del unreachable 192.168.77.0/24
  sudo nmcli device connect "$IFACE" > /dev/null
  recovered_checks nonet
  ;;

fault-refuse | fault-tarpit)
  # §8.9 cases 4 (connection refused) and 5 (accepted, never answered),
  # injected on the server by run.sh.
  fault_checks $((PROBE_TIMEOUT + 3)) "${phase#fault-}"
  ;;

recovered-refuse | recovered-tarpit)
  recovered_checks "${phase#recovered-}"
  ;;

crash)
  pid=$(systemctl --user show -p MainPID --value "$UNIT")
  kill -9 "$pid"
  sleep 1
  stat "$MNT" > /dev/null 2> "$WORK/stat-err"
  echo "  right after kill -9: $(cat "$WORK/stat-err")"
  # systemd restarts it (Restart=on-failure, RestartSec=5) and it clears the dead mount.
  check "systemd restarted the daemon after kill -9, and it mounted" restarted "$pid"
  check "hydrated content survived the crash" sha_ok Media/big.bin
  check "tree intact after crash" tree_matches
  check "stubs still hydrate after crash" sha_ok "$(first_stub)"
  ;;

crash-upload)
  # kill -9 at awkward moments: with a change still in its debounce, in the
  # middle of an upload, and in the middle of a download.
  W=$MNT/Work
  restart_after_kill() {
    local pid
    pid=$(systemctl --user show -p MainPID --value "$UNIT")
    kill -9 "$pid"
    restarted "$pid"
  }
  printf 'not yet uploaded\n' > "$W/debounced.txt"
  check "daemon killed with a change in its debounce, and restarted" restart_after_kill
  check "the change still reaches the remote" eventually 30 remote_is Work/debounced.txt "not yet uploaded"

  dd if=/dev/urandom of="$W/crash-upload.bin" bs=1M count=128 status=none
  sha=$(sha256sum < "$W/crash-upload.bin" | cut -d' ' -f1)
  sleep $((UPLOAD_DELAY + 1)) # the upload is under way
  echo "  remote size at kill: $(remote stat -c %s data/Work/crash-upload.bin 2>/dev/null || echo none)"
  check "daemon killed during an upload, and restarted" restart_after_kill
  check "local file intact after the crash" test "$(sha256sum < "$W/crash-upload.bin" | cut -d' ' -f1)" = "$sha"
  check "the upload completes after the restart" \
    eventually 60 sh -c "[ \"\$(ssh -q -i ~/.ssh/e2e_key remote@$SERVER_IP sha256sum data/Work/crash-upload.bin | cut -d' ' -f1)\" = $sha ]"

  (cat "$MNT/Media/big2.bin" > /dev/null 2>&1 &)
  sleep 0.3
  check "daemon killed during a download, and restarted" restart_after_kill
  check "the interrupted download works afterwards" sha_ok Media/big2.bin
  check "tree intact after the crashes" tree_matches
  check "synced files show as local" eventually 10 test "$(status_of Work/crash-upload.bin)" = local
  ;;

final-tree)
  # No loss or duplication: the remote ends up exactly like the local Work/.
  check "remote Work/ matches local Work/" eventually 30 work_trees_match
  diff <(work_tree "$MNT") <(remote_work_tree) | head -20
  check "nothing left pending" test -z "$(cd "$MNT" && find Work -type f -exec cloudfs status {} + | grep -v -e '^local ' -e '^cloud-only ')"
  ;;

stop)
  check "daemon stops cleanly" systemctl --user stop "$UNIT"
  check "unmounted on stop" sh -c "! findmnt '$MNT' > /dev/null"
  check "downloaded files are in the plain directory" sh -c "[ \"\$(sha256sum < '$MNT/Work/vim-me.txt' | cut -d' ' -f1)\" = \"\$(printf 'edited offline vim-me\n' | sha256sum | cut -d' ' -f1)\" ]"
  check "stubs can't be read by mistake" sh -c "! cat '$MNT/Projects/p20/src/file25.go' 2> /dev/null"
  ;;

*)
  echo "unknown phase $phase" >&2; exit 2;;
esac
finish
