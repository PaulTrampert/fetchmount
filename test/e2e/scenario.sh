#!/bin/bash
# M0 end-to-end scenario steps, run inside the client VM as `vagrant`:
#
#   scenario.sh <phase>
#
# run.sh calls the phases in order and changes the network link between
# them. Each phase prints PASS/FAIL lines and exits non-zero on any failure.
set -uo pipefail

PROFILE=e2e
MNT=~/Cloud
UNIT=cloudfsd@$PROFILE
WORK=~/e2e-work
HYDRATE_TIMEOUT=10
SERVER_IP=${SERVER_IP:-192.168.77.10}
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
sha_ok() { # sha_ok <relpath>: content matches the server manifest
  local want got
  want=$(awk -v p="$1" '{h=$1; sub(/^[^ ]+  /, ""); if ($0 == p) print h}' "$WORK/manifest.sha256")
  got=$(sha256sum < "$MNT/$1" | cut -d' ' -f1)
  [ -n "$want" ] && [ "$want" = "$got" ]
}
mounted() { findmnt -n -o FSTYPE "$MNT" | grep -qx 'fuse.cloudfs'; }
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
  [ "$(find "$MNT" -mindepth 1 | wc -l)" = "$(wc -l < "$WORK/manifest.tree")" ] || { echo "  entry count differs"; bad=1; }
  [ "$bad" = 0 ]
}
first_stub() { # a file that is still cloud-only
  local p
  for p in $(awk '$1 == "f" && $3 ~ /^Projects\// {print $3}' "$WORK/manifest.tree"); do
    [ "$(status_of "$p")" = cloud-only ] && { echo "$p"; return; }
  done
}
stub_read_fails_in_time() {
  local p t0 dt
  p=$(first_stub)
  t0=$(now)
  if cat "$MNT/$p" > /dev/null 2> "$WORK/err"; then
    echo "  read of stub $p succeeded while offline"; return 1
  fi
  dt=$(elapsed "$t0")
  echo "  $p: $(cat "$WORK/err") after ${dt}s"
  grep -q 'Input/output error' "$WORK/err" && lt "$dt" $((HYDRATE_TIMEOUT + 10))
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
  echo "hydrate_timeout = \"${HYDRATE_TIMEOUT}s\"" >> ~/.config/cloudfs/config.toml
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

offline)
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
  check "stub read fails with EIO within the hydrate timeout" stub_read_fails_in_time
  check "failed read leaves the file cloud-only" test "$(status_of Projects/p01/src/file01.go)" = cloud-only
  ;;

offline-restart)
  # R8 across a daemon restart: starts and mounts without the network.
  t0=$(now)
  check "daemon restarts while offline" systemctl --user restart "$UNIT"
  echo "  restart took $(elapsed "$t0")s"
  check "mounted again" wait_mounted
  ls -R "$MNT" > "$WORK/ls-R.offline2"
  check "ls -R after offline restart matches" cmp -s "$WORK/ls-R.online" "$WORK/ls-R.offline2"
  check "hydrated file still local" test "$(status_of Media/big.bin)" = local
  check "hydrated file readable after offline restart" sha_ok Documents/notes.md
  check "stub read fails with EIO within the hydrate timeout" stub_read_fails_in_time
  ;;

reconnect)
  p=$(first_stub)
  ok=1
  for i in 1 2 3; do
    if sha_ok "$p" 2> /dev/null; then ok=0; break; fi
    echo "  attempt $i to read $p failed; retrying"
    sleep 2
  done
  check "stub hydrates after the network returns" test $ok = 0
  check "hydrated file shows as local" test "$(status_of "$p")" = local
  # Hydrate a whole subtree with grep -r (each file downloaded once).
  check "grep -r over a subtree hydrates it" \
    test "$(grep -rh 'project 07' "$MNT/Projects/p07/src" --include='*.go' | wc -l)" = 25
  ;;

crash)
  pid=$(systemctl --user show -p MainPID --value "$UNIT")
  kill -9 "$pid"
  sleep 1
  stat "$MNT" > /dev/null 2> "$WORK/stat-err"
  echo "  right after kill -9: $(cat "$WORK/stat-err")"
  # systemd restarts it (Restart=on-failure, RestartSec=5) and it clears the dead mount.
  for _ in $(seq 1 40); do
    npid=$(systemctl --user show -p MainPID --value "$UNIT")
    [ "$npid" != 0 ] && [ "$npid" != "$pid" ] && mounted && break
    sleep 0.5
  done
  check "systemd restarted the daemon after kill -9" test "$npid" != 0 -a "$npid" != "$pid"
  check "mounted again after crash" wait_mounted
  check "hydrated content survived the crash" sha_ok Media/big.bin
  check "tree intact after crash" tree_matches
  check "stubs still hydrate after crash" sha_ok "$(first_stub)"
  ;;

stop)
  check "daemon stops cleanly" systemctl --user stop "$UNIT"
  check "unmounted on stop" sh -c "! findmnt '$MNT' > /dev/null"
  ;;

*)
  echo "unknown phase $phase" >&2; exit 2;;
esac
finish
