#!/bin/bash
# M0 + M1 end-to-end test (PLAN.md §14 exit criteria) in VirtualBox VMs.
# Usage (from the repo root): make e2e    — or, after `make build test-fuse`:
#   test/e2e/run.sh
# Results: test/e2e/artifacts/{e2e.log,daemon.log}
set -uo pipefail
cd "$(dirname "$0")"
mkdir -p artifacts
: > artifacts/e2e.log

CLIENT_VM=cloudfs-e2e-client
CLIENT_IP=192.168.77.11

vagrant up server client || exit 1
vagrant rsync client > /dev/null || exit 1

# Fresh test data on the server (the tests change it).
vagrant ssh server -c 'sudo bash -s' < provision/fixture.sh 2> /dev/null || exit 1

# Authorise the client's key on the server.
pub=$(vagrant ssh client -c 'cat ~/.ssh/e2e_key.pub' 2> /dev/null | tr -d '\r')
vagrant ssh server -c "echo '$pub' | sudo tee /home/remote/.ssh/authorized_keys > /dev/null" 2> /dev/null

log() { echo "== $*" | tee -a artifacts/e2e.log; }

link() {
  log "network cable: $1"
  VBoxManage controlvm "$CLIENT_VM" setlinkstate2 "$1"
  sleep 2
}

# Server-side faults (PLAN.md §8.9), see provision/fault.sh.
fault() {
  log "server fault: $1"
  vagrant ssh server -c "sudo bash -s $1 $CLIENT_IP" < provision/fault.sh 2> /dev/null
}

failed=()
phase() {
  vagrant ssh client -c "/e2e/scenario.sh $1" 2> /dev/null | tee -a artifacts/e2e.log
  [ "${PIPESTATUS[0]}" = 0 ] || failed+=("$1")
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
phase stop

vagrant ssh client -c 'journalctl --user -u cloudfsd@e2e --no-pager -o short-precise' \
  > artifacts/daemon.log 2> /dev/null

echo
grep -c '^PASS' artifacts/e2e.log | xargs printf '%s checks passed\n'
if [ ${#failed[@]} -gt 0 ]; then
  echo "FAILED phases: ${failed[*]}"
  grep '^FAIL' artifacts/e2e.log
  exit 1
fi
echo "All phases passed."
