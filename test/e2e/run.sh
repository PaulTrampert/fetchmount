#!/bin/bash
# M0 end-to-end test (PLAN.md §14 exit criteria) in VirtualBox VMs.
# Usage (from the repo root): make e2e    — or, after `make build test-fuse`:
#   test/e2e/run.sh
# Results: test/e2e/artifacts/{e2e.log,daemon.log}
set -uo pipefail
cd "$(dirname "$0")"
mkdir -p artifacts
: > artifacts/e2e.log

CLIENT_VM=cloudfs-e2e-client

vagrant up server client || exit 1
vagrant rsync client > /dev/null || exit 1

# Authorise the client's key on the server.
pub=$(vagrant ssh client -c 'cat ~/.ssh/e2e_key.pub' 2> /dev/null | tr -d '\r')
vagrant ssh server -c "echo '$pub' | sudo tee /home/remote/.ssh/authorized_keys > /dev/null" 2> /dev/null

link() {
  echo "== network cable: $1" | tee -a artifacts/e2e.log
  VBoxManage controlvm "$CLIENT_VM" setlinkstate2 "$1"
  sleep 2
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
link off
phase offline
phase offline-restart
link on
phase reconnect
phase crash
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
