#!/bin/bash
# M0 + M1 + M2 end-to-end test (PLAN.md §14 exit criteria) in VirtualBox VMs,
# over one protocol (M4: the same checks on more than one backend).
# Usage (from the repo root): make e2e    — or, after `make build test-fuse e2e-tools`:
#   test/e2e/run.sh [sftp|webdav]     (default sftp)
# Results: test/e2e/artifacts/<protocol>/{e2e.log,daemon.log,peer-daemon.log}
set -uo pipefail
cd "$(dirname "$0")"

PROTO=${1:-sftp}
case $PROTO in
sftp) REMOTE=srv:data PORT=22 ;;
webdav) REMOTE=dav: PORT=8080 ;; # davserver serves ~remote/data at its root
*) echo "usage: $0 [sftp|webdav]" >&2; exit 2 ;;
esac
OUT=artifacts/$PROTO
mkdir -p "$OUT"
: > "$OUT/e2e.log"

CLIENT_IP=192.168.77.11

vagrant up server client || exit 1
vagrant rsync client > /dev/null || exit 1
vagrant rsync server > /dev/null || exit 1

# Fresh test data on the server (the tests change it).
vagrant ssh server -c 'sudo bash -s' < provision/fixture.sh 2> /dev/null || exit 1

# Authorise the client's key on the server.
pub=$(vagrant ssh client -c 'cat ~/.ssh/e2e_key.pub' 2> /dev/null | tr -d '\r')
vagrant ssh server -c "echo '$pub' | sudo tee /home/remote/.ssh/authorized_keys > /dev/null" 2> /dev/null

log() { echo "== $*" | tee -a "$OUT/e2e.log"; }

link() {
  log "network cable: $1"
  VBoxManage controlvm "$(cat .vagrant/machines/client/virtualbox/id)" setlinkstate2 "$1"
  sleep 2
}

# Server-side faults (PLAN.md §8.9), see provision/fault.sh.
fault() {
  log "server fault: $1"
  # A fault that wasn't put in place would make its phase test nothing.
  vagrant ssh server -c "sudo bash -s $1 $CLIENT_IP $PORT" < provision/fault.sh 2> "$OUT/fault.err" ||
    { cat "$OUT/fault.err" | tee -a "$OUT/e2e.log"; failed+=("fault-$1"); }
}

failed=()
phase() {
  vagrant ssh client -c "E2E_REMOTE=$REMOTE E2E_PORT=$PORT /e2e/scenario.sh $1" 2> /dev/null | tee -a "$OUT/e2e.log"
  [ "${PIPESTATUS[0]}" = 0 ] || failed+=("$1")
}
# The second machine (M2), on the server VM: peer.sh.
peer() {
  vagrant ssh server -c "/e2e/peer.sh $1" 2> /dev/null | tee -a "$OUT/e2e.log"
  [ "${PIPESTATUS[0]}" = 0 ] || failed+=("peer-$1")
}

link on
phase fuse-tests
phase setup
phase online
phase writes
link off                # §8.9 case 2: the established connection dies
phase offline
phase offline-restart   # §8.9 case 1: fresh connections go nowhere
link on
phase reconnect
phase nonet             # §8.9 case 3: no network at all (inside the client)
fault refuse
phase fault-refuse
fault clear
phase recovered-refuse
fault tarpit
phase fault-tarpit
fault clear
phase recovered-tarpit
phase crash
phase crash-upload
phase final-tree
phase remote-changes    # M2: someone else changes the remote
phase pin               # M7a: always keep on this device
phase free              # M7a: free up space
phase lru               # M7a: the size limit
peer setup              # M2: a second machine on the same remote
phase conflict-prep
link off
phase conflict-offline
peer edit               # ... edits the same files meanwhile
link on
phase conflict          # both versions kept, a notification, nothing lost
peer after-conflict
phase resolve
peer after-resolve
peer stop
phase profile-remove    # M5: removing a profile while it runs
phase stop

vagrant ssh client -c 'journalctl --user -u fetchmountd@e2e --no-pager -o short-precise' \
  > "$OUT/daemon.log" 2> /dev/null
vagrant ssh server -c 'journalctl --user -u fetchmountd@peer --no-pager -o short-precise' \
  > "$OUT/peer-daemon.log" 2> /dev/null

echo
grep -c '^PASS' "$OUT/e2e.log" | xargs printf "%s checks passed ($PROTO)\\n"
if [ ${#failed[@]} -gt 0 ]; then
  echo "FAILED phases: ${failed[*]}"
  grep '^FAIL' "$OUT/e2e.log"
  exit 1
fi
echo "All phases passed ($PROTO)."
