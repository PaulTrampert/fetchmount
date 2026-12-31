#!/bin/bash
# End-to-end scenario steps (M0, M1, M2), run inside the client VM as `vagrant`:
#
#   scenario.sh <phase>
#
# run.sh calls the phases in order and changes the network link (and the
# server) between them. Each phase prints PASS/FAIL lines and exits
# non-zero on any failure.
set -uo pipefail

PROFILE=e2e
MNT=~/Cloud
UNIT=fetchmountd@$PROFILE
WORK=~/e2e-work
HYDRATE_TIMEOUT=10
PROBE_TIMEOUT=3
UPLOAD_DELAY=1
POLL_INTERVAL=5
NOTES=$HOME/e2e-work/notifications.jsonl # what the stand-in notification server received
SERVER_IP=${SERVER_IP:-192.168.77.10}
# The protocol under test (run.sh): the rclone remote and the server's port.
REMOTE=${E2E_REMOTE:-srv:data}
PORT=${E2E_PORT:-22}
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

status_of() { fetchmount status "$MNT/$1" 2>/dev/null | awk '{print $1}'; }
# For `eventually`: these re-read every time they're tried (a "$(...)" in
# the arguments would be expanded once, before the first try).
status_is() { [ "$(status_of "$1")" = "$2" ]; }   # status_is <relpath> <status>
file_is() { [ "$(cat "$1" 2>/dev/null)" = "$2" ]; } # file_is <path> <content>
connectivity() { getfattr -n user.fetchmount.connectivity --only-values "$MNT" 2>/dev/null; }
# The profile's state on the root (attention|error|paused|offline|syncing|synced).
profile_state() { getfattr -n user.fetchmount.profile --only-values "$MNT" 2>/dev/null; }
profile_is() { [ "$(profile_state)" = "$1" ]; }
sha_ok() { # sha_ok <relpath>: content matches the server manifest
  local want got
  want=$(awk -v p="$1" '{h=$1; sub(/^[^ ]+  /, ""); if ($0 == p) print h}' "$WORK/manifest.sha256")
  got=$(sha256sum < "$MNT/$1" | cut -d' ' -f1)
  [ -n "$want" ] && [ "$want" = "$got" ]
}
mounted() { findmnt -n -o FSTYPE "$MNT" | grep -qx 'fuse.fetchmount'; }
# Space/ (M7a). space_ok <path under Space/>: content matches the server.
space_ok() {
  local want got
  want=$(awk -v p="$1" '{h=$1; sub(/^[^ ]+  /, ""); if ($0 == p) print h}' "$WORK/space.sha256")
  got=$(sha256sum < "$MNT/Space/$1" | cut -d' ' -f1)
  [ -n "$want" ] && [ "$want" = "$got" ]
}
is_pinned() { [ "$(getfattr -n user.fetchmount.pinned --only-values "$MNT/$1" 2>/dev/null)" = 1 ]; }
info_of() { fetchmount info "$PROFILE" 2>/dev/null | awk -F': *' -v k="$1" '$1 == k {print $2}'; }
local_size() { info_of "local size"; }
# all_status <dir> <status>: every file below dir (relative to the mount) has status.
all_status() { [ -z "$(cd "$MNT" && find "$1" -type f -exec fetchmount status {} + | grep -v "^$2 ")" ]; }
blocks_of() { stat -c %b "$MNT/$1"; } # disk blocks in use (0 when cloud-only)
same_as_remote() { # same_as_remote <relpath>: the local file's content is the server's
  [ "$(sha256sum < "$MNT/$1" | cut -d' ' -f1)" = "$(remote sha256sum "$(printf %q "data/$1")" | cut -d' ' -f1)" ]
}
under_10m() { [ "$(local_size)" -le $((10 << 20)) ]; }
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
  # Work/, Shared/ and Space/ are where the tests make changes; they aren't in the manifest.
  # Nor is the root's .directory, the daemon's own (the folder's icon in Dolphin).
  [ "$(find "$MNT" -mindepth 1 \( -path "$MNT/Work" -o -path "$MNT/Shared" -o -path "$MNT/Space" -o -path "$MNT/.directory" \) -prune -o -print | wc -l)" = "$(wc -l < "$WORK/manifest.tree")" ] ||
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
# The test logs in with a key of its own, not the daemon's (~/.ssh/e2e_key,
# the srv remote's), so that run.sh can tell its logins apart from the
# daemon's in the server's journal (#91).
TEST_KEY=~/.ssh/e2e_test_key
remote() { ssh -q -i $TEST_KEY -o BatchMode=yes -o ConnectTimeout=5 "remote@$SERVER_IP" "$@"; }
# Paths are quoted for the remote shell (conflict copies have spaces).
remote_is() { # remote_is <relpath> <content>
  [ "$(remote cat "$(printf %q "data/$1")" 2>/dev/null)" = "$2" ]
}
remote_gone() { ! remote test -e "$(printf %q "data/$1")"; }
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
  check "the root's profile state is offline" eventually 5 profile_is offline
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
  check "the root's profile state is synced again ($(profile_state) at first)" eventually 10 profile_is synced
}

phase=${1:?phase}
echo "== phase: $phase"
case $phase in

fuse-tests)
  # The FUSE frontend's mount tests (go test -tags fuse), against an in-memory remote.
  # The file.go:line: messages say why a test failed (#166); the daemon's own log lines are left out.
  cd "$WORK" && /opt/fetchmount/bin/fuse.test -test.v -test.count=1 2>&1 | grep -E '^(=== RUN|--- |PASS|FAIL|ok)|^ +([A-Za-z0-9_]+\.go:[0-9]+: |--- )'
  check "go FUSE mount tests" test "${PIPESTATUS[0]}" = 0
  ;;

setup)
  scp -q -i $TEST_KEY -o StrictHostKeyChecking=accept-new \
    "remote@$SERVER_IP:manifest.sha256" "remote@$SERVER_IP:manifest.tree" "remote@$SERVER_IP:space.sha256" "$WORK/"
  check "fetched server manifest ($(wc -l < "$WORK/manifest.sha256") files)" test -s "$WORK/manifest.sha256"
  systemctl --user stop "$UNIT" 2> /dev/null
  fusermount3 -uz "$MNT" 2> /dev/null
  # Not all of ~/.config/fetchmount: remotes.conf may hold remotes set up by
  # hand (cloud.sh's), with tokens in them.
  rm -rf ~/.config/fetchmount/config.toml ~/.local/state/fetchmount "$MNT"
  # The remotes under test, set up the way a user would (PLAN.md §14, M5).
  fetchmount remote delete srv > /dev/null 2>&1
  fetchmount remote delete dav > /dev/null 2>&1
  check "fetchmount remote add srv (sftp)" fetchmount remote add srv sftp host="$SERVER_IP" user=remote \
    key_file=~/.ssh/e2e_key shell_type=unix md5sum_command=md5sum sha1sum_command=sha1sum
  check "fetchmount remote add dav (webdav)" fetchmount remote add dav webdav url="http://$SERVER_IP:8080" vendor=other
  check "remotes are in fetchmount's own file, owner-only" \
    test "$(stat -c %a ~/.config/fetchmount/remotes.conf)" = 600
  check "fetchmount init" fetchmount init "$PROFILE" --local "$MNT" --remote "$REMOTE" --no-start
  cat >> ~/.config/fetchmount/config.toml <<EOF
hydrate_timeout = "${HYDRATE_TIMEOUT}s"
probe_timeout = "${PROBE_TIMEOUT}s"
upload_delay = "${UPLOAD_DELAY}s"
poll_interval = "${POLL_INTERVAL}s"
EOF
  # A stand-in desktop notification server on the session bus (the VM is
  # headless), recording every notification.
  rm -f "$NOTES"
  mkdir -p ~/.config/systemd/user
  cat > ~/.config/systemd/user/fakenotifyd.service <<EOF
[Service]
Type=dbus
BusName=org.freedesktop.Notifications
ExecStart=/opt/fetchmount/bin/fakenotifyd $NOTES
EOF
  systemctl --user daemon-reload
  check "notification server runs" systemctl --user restart fakenotifyd
  check "fetchmount start: returns once mounted (Type=notify)" fetchmount start "$PROFILE"
  check "mounted as fuse.fetchmount" mounted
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
    sh -c "getfattr -n user.fetchmount.status --only-values '$MNT/Media/big.bin' | grep -qx cloud-only"
  check "getfattr shows connectivity on the root" test "$(connectivity)" = online
  check "getfattr shows the profile state on the root" eventually 10 profile_is synced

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
    cmp -s ~/viewer-out/"2027 plan.txt" <(printf 'Plan for 2027:\n- ship fetchmount\n')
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
    eventually 30 sh -c "[ \"\$(sha256sum < '$W/upload.bin' | cut -d' ' -f1)\" = \"\$(ssh -q -i $TEST_KEY remote@$SERVER_IP sha256sum data/Work/upload.bin | cut -d' ' -f1)\" ]"
  check "editor temporaries never reach the remote" \
    test -z "$(remote "find data -name '*.swp' -o -name '*~' -o -name 4913 -o -name '.goutputstream-*'")"
  check "synced files show as local" eventually 10 status_is Work/vim-me.txt local
  check "remote Work/ matches local Work/" eventually 10 work_trees_match

  # A change the remote refuses holds only the changes on its own paths
  # (#79): a file in a folder the server won't let us write to keeps
  # failing, and a file saved after it elsewhere still goes up. Once the
  # folder is writable again, Sync Now (refresh) sends it at once.
  mkdir "$W/locked"
  check "a new folder reaches the remote" eventually 30 remote test -d data/Work/locked
  remote chmod 555 data/Work/locked
  printf 'refused\n' > "$W/locked/refused.txt"
  printf 'not held\n' > "$W/after-refused.txt"
  check "an upload the server refuses shows as an error" eventually 30 status_is Work/locked/refused.txt error
  check "a change saved after it elsewhere still reaches the remote" \
    eventually 30 remote_is Work/after-refused.txt "not held"
  check "the refused upload still waits" remote_gone Work/locked/refused.txt
  remote chmod 755 data/Work/locked
  check "Sync Now" sh -c "fetchmount refresh $PROFILE > /dev/null"
  check "the refused upload goes once the server takes it" eventually 10 remote_is Work/locked/refused.txt refused
  check "and is synced" eventually 10 status_is Work/locked/refused.txt local
  check "remote Work/ still matches local Work/" eventually 10 work_trees_match
  ls -R "$MNT" > "$WORK/ls-R.online" # the baseline for the offline listing
  ;;

parallel-reads)
  # Many stubs read at once, as a thumbnailer, an indexer or grep -r does
  # (#109). The daemon caps its remote operations in flight, so on SFTP it
  # doesn't open an SSH connection per read, which tripped sshd's
  # MaxStartups and failed reads. run.sh checks the daemon's logins in
  # this step. Projects/p10..p17: 400 small files; the other phases name
  # files in p01, p07 and p20, and some need them still cloud-only.
  awk '$1 == "f" && $3 ~ /^Projects\/p1[0-7]\// {print $3}' "$WORK/manifest.tree" > "$WORK/parallel.list"
  awk 'NR == FNR {want[$0]; next} {h = $1; p = $0; sub(/^[^ ]+  /, "", p); if (p in want) print h "  " p}' \
    "$WORK/parallel.list" "$WORK/manifest.sha256" | sort -k2 > "$WORK/parallel.want"
  n=$(wc -l < "$WORK/parallel.list")
  check "$n files to read, all cloud-only" sh -c "[ $n = 400 ] && cd '$MNT' &&
    [ -z \"\$(xargs -d '\n' fetchmount status < '$WORK/parallel.list' | grep -v '^cloud-only ')\" ]"
  t0=$(now)
  (cd "$MNT" && xargs -d '\n' -P 32 -n 4 sha256sum < "$WORK/parallel.list") 2> "$WORK/parallel.err" |
    sort -k2 > "$WORK/parallel.got"
  echo "  read $n stubs 32 at a time in $(elapsed "$t0")s"
  check "every read succeeded ($(grep -c . "$WORK/parallel.err") errors)" test ! -s "$WORK/parallel.err"
  head -3 "$WORK/parallel.err"
  check "every file has the server's content" cmp -s "$WORK/parallel.want" "$WORK/parallel.got"
  check "the profile state is synced, not error" eventually 10 profile_is synced
  ;;

offline)
  # §8.9 case 2: the link is down, and the daemon's SFTP connection with it.
  check "client cannot reach the server" sh -c "! timeout 3 bash -c '</dev/tcp/$SERVER_IP/$PORT' 2>/dev/null"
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
  check "client has no route to the server" sh -c "! timeout 3 bash -c '</dev/tcp/$SERVER_IP/$PORT' 2>/dev/null"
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
    eventually 60 sh -c "[ \"\$(ssh -q -i $TEST_KEY remote@$SERVER_IP sha256sum data/Work/crash-upload.bin | cut -d' ' -f1)\" = $sha ]"

  (cat "$MNT/Media/big2.bin" > /dev/null 2>&1 &)
  sleep 0.3
  check "daemon killed during a download, and restarted" restart_after_kill
  check "the interrupted download works afterwards" sha_ok Media/big2.bin
  check "tree intact after the crashes" tree_matches
  check "synced files show as local" eventually 10 status_is Work/crash-upload.bin local
  ;;

final-tree)
  # No loss or duplication: the remote ends up exactly like the local Work/.
  check "remote Work/ matches local Work/" eventually 30 work_trees_match
  diff <(work_tree "$MNT") <(remote_work_tree) | head -20
  check "nothing left pending" test -z "$(cd "$MNT" && find Work -type f -exec fetchmount status {} + | grep -v -e '^local ' -e '^cloud-only ')"
  ;;

remote-changes)
  # Someone else changes the remote (here: straight over SSH on the server).
  S=$MNT/Shared
  check "a file is downloaded" test "$(cat "$S/changed.txt")" = "original changed"
  cat "$S/deleted.txt" > /dev/null
  remote 'cd data/Shared && printf "changed on the server, longer\n" > changed.txt &&
    rm deleted.txt stub-gone.txt && mv renamed.txt renamed2.txt &&
    printf "stub changed on the server\n" > stub-changed.txt &&
    mkdir -p new/deep && printf "new on the server\n" > new/deep/new.txt'
  t0=$(now)
  check "a downloaded file shows the remote's change (poll every ${POLL_INTERVAL}s)" \
    eventually $((POLL_INTERVAL * 3)) file_is "$S/changed.txt" "changed on the server, longer"
  echo "  seen after $(elapsed "$t0")s"
  check "and is still local" test "$(status_of Shared/changed.txt)" = local
  check "its size follows" test "$(stat -c %s "$S/changed.txt")" = 30
  check "a new remote tree appears, cloud-only" eventually 10 status_is Shared/new/deep/new.txt cloud-only
  check "and reads right" test "$(cat "$S/new/deep/new.txt")" = "new on the server"
  # Within the kernel's 1 s entry timeout: invalidations are asynchronous.
  check "a downloaded file deleted on the remote goes" eventually 3 test ! -e "$S/deleted.txt"
  check "a stub deleted on the remote goes" eventually 3 test ! -e "$S/stub-gone.txt"
  check "a rename on the remote shows" sh -c "[ ! -e '$S/renamed.txt' ] && [ \"\$(cat '$S/renamed2.txt')\" = 'original renamed' ]"
  check "a changed stub stays cloud-only with the new size" \
    sh -c "[ \"\$(stat -c %s '$S/stub-changed.txt')\" = 27 ] && [ \"\$(fetchmount status '$S/stub-changed.txt' | cut -d' ' -f1)\" = cloud-only ]"
  # fetchmount refresh: no waiting for the poll.
  remote 'printf "right now\n" > data/Shared/instant.txt'
  check "fetchmount refresh returns once changes are applied" fetchmount refresh "$PROFILE"
  check "the change is there at once" test "$(cat "$S/instant.txt")" = "right now"
  fetchmount info "$PROFILE" > "$WORK/info"
  check "fetchmount info: polling, online, no conflicts" \
    sh -c "grep -q 'watching: *poll' '$WORK/info' && grep -q 'connectivity: *online' '$WORK/info' && grep -q 'conflicts: *0' '$WORK/info'"
  check "fetchmount hydrate downloads a directory" fetchmount hydrate "$S/new"
  check "now local" test "$(status_of Shared/new/deep/new.txt)" = local
  ;;

pin)
  # M7a: pinned files and folders are kept on this device.
  S=$MNT/Space/Pinned
  check "fetchmount pin a folder" fetchmount pin "$S"
  check "pinning is inherited (xattr)" is_pinned Space/Pinned/sub/c.bin
  check "... and only below the folder" eval '! is_pinned hello.txt'
  check "the whole folder downloads without being opened" eventually 30 all_status Space/Pinned pinned
  check "with the right content" eval 'space_ok Pinned/a.bin && space_ok Pinned/sub/c.bin'
  remote 'head -c 1M /dev/urandom > data/Space/Pinned/sub/new.bin'
  check "fetchmount refresh" fetchmount refresh "$PROFILE"
  check "a file added on the remote arrives, unopened" eventually 30 status_is Space/Pinned/sub/new.bin pinned
  check "with the remote's content" same_as_remote Space/Pinned/sub/new.bin
  out=$(fetchmount free "$S" 2>&1)
  check "free refuses pinned files without --unpin" grep -q 'is pinned' <<< "$out"
  check "... and leaves them" status_is Space/Pinned/a.bin pinned
  # Kept across a restart; a file added while the daemon is down arrives
  # with the start-up listing.
  systemctl --user stop "$UNIT"
  remote 'head -c 1M /dev/urandom > data/Space/Pinned/while-down.bin'
  check "daemon restarts" fetchmount start "$PROFILE"
  check "still pinned after the restart" is_pinned Space/Pinned/sub
  check "pinned files still downloaded" all_status Space/Pinned/sub pinned
  check "a file added while the daemon was down arrives" eventually 30 status_is Space/Pinned/while-down.bin pinned
  # Unpinning a file in the pinned folder: it stays downloaded (until
  # freed); the rest stays pinned.
  check "fetchmount unpin a file in the folder" fetchmount unpin "$S/b.bin"
  check "it shows as local, not pinned" status_is Space/Pinned/b.bin local
  check "the others stay pinned" status_is Space/Pinned/a.bin pinned
  check "fetchmount pin it again" fetchmount pin "$S/b.bin"
  check "pinned again" status_is Space/Pinned/b.bin pinned
  ;;

free)
  # M7a: "Free up space": downloaded files become cloud-only again, the
  # remote is untouched, and changed or open files are kept.
  F=$MNT/Space/Free
  check "files downloaded" eval 'space_ok Free/keep.bin && space_ok Free/open.bin && space_ok Free/sub/deep.bin && cat "$F/change.txt" > /dev/null'
  check "pause (so a change stays unsent)" fetchmount pause "$PROFILE"
  check "the root's profile state is paused" eventually 5 profile_is paused
  printf 'changed here\n' >> "$F/change.txt"
  check "the change is pending" status_is Space/Free/change.txt pending-upload
  exec 3< "$F/open.bin"
  before=$(local_size)
  out=$(fetchmount free "$F" 2>&1)
  rc=$?
  echo "$out" | sed 's/^/  | /'
  check "free reports what it kept (exit status 1)" test "$rc" = 1
  check "a changed file is kept" grep -q 'change.txt: it has changes not uploaded yet' <<< "$out"
  check "... still pending" status_is Space/Free/change.txt pending-upload
  check "an open file is kept" grep -q 'open.bin: it is open' <<< "$out"
  check "... still local" status_is Space/Free/open.bin local
  check "the rest is cloud-only" eval 'status_is Space/Free/keep.bin cloud-only && status_is Space/Free/sub/deep.bin cloud-only'
  check "and takes no disk blocks" eventually 3 test "$(blocks_of Space/Free/keep.bin)" = 0
  check "local usage went down by 2 MiB" test $((before - $(local_size))) = $((2 << 20))
  check "the remote still has them" remote test -e data/Space/Free/keep.bin
  open_ok() { [ "$(sha256sum <&3 | cut -d' ' -f1)" = "$(awk '$2 == "Free/open.bin" {print $1}' "$WORK/space.sha256")" ]; }
  check "the open file still reads" open_ok
  exec 3<&-
  # (eventually: the kernel tells the daemon of the close just after it)
  check "once closed, it can be freed" eventually 5 fetchmount free "$F/open.bin"
  check "it is cloud-only" status_is Space/Free/open.bin cloud-only
  check "a freed file downloads again when read" space_ok Free/keep.bin
  check "resume" fetchmount resume "$PROFILE"
  check "the kept change is uploaded" eventually 30 remote_is Space/Free/change.txt "$(printf 'original change\nchanged here')"
  check "the root's profile state is synced after resuming" eventually 10 profile_is synced
  check "then it can be freed" eventually 10 fetchmount free "$F/change.txt"
  check "and reads back from the remote" file_is "$F/change.txt" "$(printf 'original change\nchanged here')"
  ;;

lru)
  # M7a: cache.max_size. With a 10 MiB limit, 30 MiB read: the least
  # recently used files are freed until local usage settles under it,
  # but never pinned or open ones (nor those used within keep_recent).
  # (grep without -q below: -q stops at the first match, journalctl then
  # dies of SIGPIPE, and pipefail fails the check.)
  t0=$(date '+%Y-%m-%d %H:%M:%S')
  printf 'cache.max_size = "10M"\ncache.keep_recent = "5s"\n' >> ~/.config/fetchmount/config.toml
  check "restart with a 10 MiB limit" fetchmount restart "$PROFILE"
  echo "  local usage before: $(local_size) bytes"
  bad=0
  for f in $(seq -w 1 15); do
    space_ok "LRU/f$f.bin" || bad=1
    [ "$f" = 01 ] && exec 4< "$MNT/Space/LRU/f01.bin" # the oldest read, but kept open
  done
  check "read 30 MiB (15 files), all right" test "$bad" = 0
  check "local usage settles under 10 MiB" eventually 90 under_10m
  echo "  local usage after: $(local_size) bytes"
  check "the pinned files were never freed" all_status Space/Pinned pinned
  check "the open file was not freed" status_is Space/LRU/f01.bin local
  check "the last file read is still local" status_is Space/LRU/f15.bin local
  check "older files were freed" status_is Space/LRU/f02.bin cloud-only
  check "the daemon logged it" eval "journalctl --user -u '$UNIT' --since '$t0' -o cat | grep 'freed least recently used file' > /dev/null"
  exec 4<&-
  # Back to no limit for the rest of the suite; the stop phase reads
  # Work/vim-me.txt from the plain directory, so it is downloaded again.
  sed -i '/^cache\./d' ~/.config/fetchmount/config.toml
  check "restart without the limit" fetchmount restart "$PROFILE"
  check "Work/vim-me.txt downloaded again" file_is "$MNT/Work/vim-me.txt" "edited offline vim-me"
  ;;

conflict-prep)
  # Before going offline: doc.txt and keep.txt are downloaded here.
  check "doc.txt downloaded" test "$(cat "$MNT/Shared/doc.txt")" = "original doc"
  check "keep.txt downloaded" test "$(cat "$MNT/Shared/keep.txt")" = "original keep"
  ;;

conflict-offline)
  # Offline, change the files the other machine is about to change too.
  S=$MNT/Shared
  printf "client's edit\n" > "$S/doc.txt"
  printf "client's keep\n" > "$S/keep.txt"
  rm "$S/plan.txt"
  check "offline edits are pending upload" test "$(status_of Shared/doc.txt)" = pending-upload
  check "offline outranks the pending edits in the root's profile state" eventually 5 profile_is offline
  ;;

conflict-hold)
  # Keep the cable out until the daemon has been offline for 8 s (#167). By
  # then the probe that found the outage is stuck on the dead connection,
  # and TCP tries that again only about 13 s and 30 s after the daemon went
  # offline. The network needs a few seconds after the cable is back, so it
  # misses the first of those, and a daemon that waits for the stuck probe
  # is still offline when the conflict phase stops waiting. Counted from
  # going offline, not from the cable, because the outage is noticed at the
  # next request or probe.
  went_offline() { journalctl --user -u "$UNIT" -o short-unix --no-pager | grep 'to=offline' | tail -1 | cut -d' ' -f1; }
  T=$(went_offline)
  check "the daemon noticed the outage" test -n "$T"
  while lt "$(elapsed "${T:-0}")" 8; do sleep 0.2; done
  echo "  offline for $(elapsed "${T:-0}")s"
  check "still offline" test "$(connectivity)" = offline
  ;;

conflict)
  # Back online: the client's changes cross the other machine's (M2 exit
  # criterion: a notification, and no data lost).
  S=$MNT/Shared
  check "monitor reports online" wait_conn online 15
  cp_of() { compgen -G "$S/doc (conflict e2e-client *).txt" | head -1; }
  has_copy() { [ -n "$(cp_of)" ]; }
  check "the local version is kept as a conflict copy" eventually 30 has_copy
  CP=$(cp_of)
  echo "  copy: $CP"
  check "the copy has the client's edit" test "$(cat "$CP")" = "client's edit"
  check "doc.txt has the other machine's edit" eventually 15 file_is "$S/doc.txt" "peer's edit"
  check "both versions are on the remote" eventually 30 remote_is "Shared/$(basename "$CP")" "client's edit"
  check "doc.txt on the remote is the other machine's" remote_is Shared/doc.txt "peer's edit"
  check "status: both are in conflict" \
    sh -c "[ \"\$(fetchmount status '$S/doc.txt' | cut -d' ' -f1)\" = conflict ] && [ \"\$(fetchmount status '$CP' | cut -d' ' -f1)\" = conflict ]"
  check "a change beats a delete on the remote: keep.txt uploaded again" \
    eventually 30 remote_is Shared/keep.txt "client's keep"
  check "a delete loses to a remote change: plan.txt is back" \
    eventually 30 file_is "$S/plan.txt" "peer's plan"
  check "and still on the remote" remote_is Shared/plan.txt "peer's plan"
  check "a notification was raised for doc.txt" \
    eventually 10 grep -q '"Summary":"Sync conflict: doc.txt"' "$NOTES"
  check "with Keep mine / Keep theirs / Keep both" \
    grep -q '"keep-local","Keep mine","keep-remote","Keep theirs","keep-both","Keep both"' "$NOTES"
  fetchmount conflicts "$MNT" > "$WORK/conflicts" 2>&1
  cat "$WORK/conflicts"
  check "fetchmount conflicts lists all three" \
    sh -c "grep -q both-changed '$WORK/conflicts' && grep -q remote-deleted '$WORK/conflicts' && grep -q local-deleted '$WORK/conflicts'"
  check "the root's profile state asks for attention" eventually 5 profile_is attention
  check "and fetchmount info agrees" test "$(info_of state)" = attention
  ;;

resolve)
  S=$MNT/Shared
  CP=$(compgen -G "$S/doc (conflict e2e-client *).txt" | head -1)
  # "Keep mine", clicked in the notification.
  id=$(python3 -c 'import json, sys
for l in open(sys.argv[1]):
    n = json.loads(l)
    if n["Summary"] == "Sync conflict: doc.txt": print(n["ID"])' "$NOTES" | tail -1)
  check "clicking Keep mine in the notification" busctl --user call org.freedesktop.Notifications \
    /org/freedesktop/Notifications org.fetchmount.Test.Notifications Invoke us "$id" keep-local
  check "puts the client's version in place" eventually 15 file_is "$S/doc.txt" "client's edit"
  check "and removes the copy" test ! -e "$CP"
  check "the remote has the client's version" eventually 30 remote_is Shared/doc.txt "client's edit"
  check "and no copy" eventually 30 remote_gone "Shared/$(basename "$CP")"
  check "doc.txt is no longer in conflict" eventually 10 status_is Shared/doc.txt local
  check "fetchmount resolve --keep remote" fetchmount resolve "$S/plan.txt" --keep remote
  check "fetchmount resolve --keep both" fetchmount resolve "$S/keep.txt" --keep both
  check "no conflicts left" sh -c "fetchmount conflicts '$MNT' | grep -qx 'No conflicts.'"
  check "the root's profile state is synced once resolved ($(profile_state) at first)" eventually 30 profile_is synced
  check "plan.txt and keep.txt are as they were" \
    sh -c "[ \"\$(cat '$S/plan.txt')\" = \"peer's plan\" ] && [ \"\$(cat '$S/keep.txt')\" = \"client's keep\" ]"
  ;;

stop)
  check "daemon stops cleanly" systemctl --user stop "$UNIT"
  check "unmounted on stop" sh -c "! findmnt '$MNT' > /dev/null"
  check "downloaded files are in the plain directory" sh -c "[ \"\$(sha256sum < '$MNT/Work/vim-me.txt' | cut -d' ' -f1)\" = \"\$(printf 'edited offline vim-me\n' | sha256sum | cut -d' ' -f1)\" ]"
  check "stubs can't be read by mistake" sh -c "! cat '$MNT/Projects/p20/src/file25.go' 2> /dev/null"
  ;;

profile-remove)
  # M5: removing a running profile, through its real systemd unit and mount.
  # It has a remote folder of its own, so the rest of the suite's data is
  # left alone.
  P=e2e-rm M=~/CloudRm
  rm_status_is() { [ "$(fetchmount status "$M/$1" 2> /dev/null | awk '{print $1}')" = "$2" ]; }
  on_server() { remote test -e "$1"; }
  says() { grep -q "$1" <<< "$2"; }
  remote \
    'rm -rf rmtest && mkdir -p rmtest/sub && echo kept > rmtest/kept.txt && echo cloud > rmtest/sub/cloud.txt'
  systemctl --user disable --now "fetchmountd@$P" 2> /dev/null
  fusermount3 -uz "$M" 2> /dev/null
  fetchmount profile remove "$P" --force --delete-files --yes > /dev/null 2>&1
  rm -rf "$M"
  check "fetchmount init $P starts it" fetchmount init "$P" --local "$M" --remote srv:rmtest
  check "... mounted, and enabled for login" sh -c "mountpoint -q '$M' && systemctl --user -q is-enabled 'fetchmountd@$P'"
  echo 'upload_delay = "1s"' >> ~/.config/fetchmount/config.toml
  check "fetchmount restart (new settings)" fetchmount restart "$P"
  check "profile list shows it running, at login" sh -c "fetchmount profile list | grep -E '^$P +' | grep -qE 'running +yes'"
  check "fetchmount stop" fetchmount stop "$P"
  check "... unmounted and disabled" sh -c "! mountpoint -q '$M' && ! systemctl --user -q is-enabled 'fetchmountd@$P'"
  check "profile list shows it stopped" sh -c "fetchmount profile list | grep -E '^$P +' | grep -qE 'stopped +no'"
  # A start that fails says why. The profile names a remote that isn't
  # set up, so fetchmountd exits at start-up (and systemd keeps retrying it).
  sed -i "s|srv:rmtest|nosuch:rmtest|" ~/.config/fetchmount/config.toml
  out=$(fetchmount start "$P" 2>&1)
  check "a failed start says so, with the daemon's log" says 'is not set up' "$out"
  out=$(fetchmount info "$P" 2>&1)
  check "fetchmount info explains the failing daemon" says 'restarting\|failed' "$out"
  check "profile list shows it failing" sh -c "fetchmount profile list | grep -E '^$P +' | grep -qE 'restarting|failed'"
  check "fetchmount stop ends the retries" fetchmount stop "$P"
  sed -i "s|nosuch:rmtest|srv:rmtest|" ~/.config/fetchmount/config.toml
  check "fetchmount start" fetchmount start "$P"
  check "a file is downloaded" eventually 20 file_is "$M/kept.txt" kept
  check "pause" fetchmount pause "$P"
  echo local > "$M/new.txt"
  check "a new file waits (paused)" eventually 10 rm_status_is new.txt pending-upload
  out=$(fetchmount profile remove "$P" 2>&1)
  check "remove refuses with a change not uploaded" says 'not yet sent' "$out"
  check "... and leaves it running" sh -c "mountpoint -q '$M' && systemctl --user -q is-active 'fetchmountd@$P'"
  check "resume" fetchmount resume "$P"
  check "the change is uploaded" eventually 20 on_server rmtest/new.txt
  # A daemon that died left a mount nothing serves (as when it was killed
  # before unmounting): kill -9, then stop the unit before systemd starts
  # it again (which would clear the mount itself).
  systemctl --user kill -s KILL "fetchmountd@$P"
  sleep 1
  systemctl --user stop "fetchmountd@$P"
  check "a dead mount is left behind" sh -c "ls '$M' 2>&1 | grep -q 'not connected'"
  check "fetchmount profile remove (clears the dead mount)" fetchmount profile remove "$P"
  check "the unit is stopped and disabled" sh -c "! systemctl --user -q is-active 'fetchmountd@$P' && ! systemctl --user -q is-enabled 'fetchmountd@$P'"
  check "unmounted" sh -c "! findmnt '$M' > /dev/null"
  check "the downloaded file is a plain file" file_is "$M/kept.txt" kept
  check "so is the uploaded one" file_is "$M/new.txt" local
  check "cloud-only files are gone (and their folder)" test ! -e "$M/sub"
  check "no .fetchmount left" test ! -e "$M/.fetchmount"
  check "its state is gone" test ! -e ~/.local/state/fetchmount/$P
  check "the profile is gone" sh -c "! grep -q 'profiles.$P' ~/.config/fetchmount/config.toml"
  check "the other profile is untouched" sh -c "fetchmount profile list | grep -qE '^$PROFILE +'"
  check "the remote is untouched" on_server rmtest/sub/cloud.txt
  rm -rf "$M"
  ;;

*)
  echo "unknown phase $phase" >&2; exit 2;;
esac
finish
