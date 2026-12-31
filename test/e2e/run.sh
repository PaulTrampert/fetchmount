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

# Authorise the client's keys on the server: the daemon's (the srv remote's
# key_file) and the test's own (scenario.sh's remote()), so that their
# logins can be told apart (#91). VMs made before the test key had one get
# it here.
keys=$(vagrant ssh client -c '[ -f ~/.ssh/e2e_test_key ] || ssh-keygen -q -t ed25519 -N "" -f ~/.ssh/e2e_test_key
  cat ~/.ssh/e2e_key.pub ~/.ssh/e2e_test_key.pub' 2> /dev/null | tr -d '\r')
vagrant ssh server -c "echo '$keys' | sudo tee /home/remote/.ssh/authorized_keys > /dev/null" 2> /dev/null
# Their fingerprints, as sshd logs them.
fingerprint() { vagrant ssh client -c "ssh-keygen -lf ~/.ssh/$1.pub" 2> /dev/null | awk '{print $2}'; }
DAEMON_FP=$(fingerprint e2e_key) TEST_FP=$(fingerprint e2e_test_key)
RUN_START=$(vagrant ssh server -c 'date "+%F %T"' 2> /dev/null | tr -d '\r')

log() { echo "== $*" | tee -a "$OUT/e2e.log"; }
# mark <step>: a line in the server's journal, so that the SSH logins that
# follow are counted against this step (ssh_logins).
mark() { vagrant ssh server -c "sudo logger -t e2e-step '$*'" 2> /dev/null; }

link() {
  log "network cable: $1"
  VBoxManage controlvm "$(cat .vagrant/machines/client/virtualbox/id)" setlinkstate2 "$1"
  sleep 2
}

# Server-side faults (PLAN.md §8.9), see provision/fault.sh.
fault() {
  log "server fault: $1"
  mark "fault $1"
  # A fault that wasn't put in place would make its phase test nothing.
  vagrant ssh server -c "sudo bash -s $1 $CLIENT_IP $PORT" < provision/fault.sh 2> "$OUT/fault.err" ||
    { cat "$OUT/fault.err" | tee -a "$OUT/e2e.log"; failed+=("fault-$1"); }
}

failed=()
phase() {
  mark "$1"
  vagrant ssh client -c "E2E_REMOTE=$REMOTE E2E_PORT=$PORT /e2e/scenario.sh $1" 2> /dev/null | tee -a "$OUT/e2e.log"
  [ "${PIPESTATUS[0]}" = 0 ] || failed+=("$1")
}
# The second machine (M2), on the server VM: peer.sh.
peer() {
  mark "peer $1"
  vagrant ssh server -c "/e2e/peer.sh $1" 2> /dev/null | tee -a "$OUT/e2e.log"
  [ "${PIPESTATUS[0]}" = 0 ] || failed+=("peer-$1")
}

link on
phase fuse-tests
phase setup
phase online
phase writes
phase parallel-reads    # #109: many reads at once stay under sshd's MaxStartups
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
phase pin               # M7a: pinned files and folders are kept on this device
phase free              # M7a: free up space
phase lru               # M7a: the size limit
peer setup              # M2: a second machine on the same remote
phase conflict-prep
link off
phase conflict-offline
peer edit               # ... edits the same files meanwhile
phase conflict-hold     # #167: an outage long enough to leave a probe stuck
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

# SSH logins to the server during each step, by key (#91): the client's
# daemon (and the CLI, which uses the same remote), the test's own
# connections from the client, and the second machine's daemon (peer.sh,
# from the server itself). A daemon that opened a connection per operation
# would show up here as many logins in the phases that read or write a lot.
vagrant ssh server -c "sudo journalctl --since '$RUN_START' --no-pager -o short-iso -t e2e-step -t sshd -t sshd-session" \
  2> /dev/null | tr -d '\r' > "$OUT/sshd.log"
awk -v d="$DAEMON_FP" -v t="$TEST_FP" '
  function flush() { if (step != "") printf "%-20s %7d %7d %7d\n", step, n["d"], n["t"], n["p"] }
  BEGIN { printf "%-20s %7s %7s %7s\n", "step", "daemon", "test", "peer" }
  $3 ~ /^e2e-step/ { flush(); step = $0; sub(/^.*e2e-step(\[[0-9]+\])?: /, "", step); split("", n); next }
  / Accepted publickey for remote / {
    k = $NF == d ? "d" : $NF == t ? "t" : "p"
    n[k]++; total[k]++
  }
  END { flush(); printf "%-20s %7d %7d %7d\n", "total", total["d"], total["t"], total["p"] }
' "$OUT/sshd.log" > "$OUT/ssh-logins.txt"

# #109: the parallel reads made few enough SSH connections at once that sshd
# dropped none of them (MaxStartups, 10 unauthenticated connections by
# default), and the daemon logged in fewer times than that in the step.
if [ "$PROTO" = sftp ]; then
  step_log() { awk -v s="$1" '$3 ~ /^e2e-step/ { on = ($0 ~ ("e2e-step(\\[[0-9]+\\])?: " s "$")); next } on' "$OUT/sshd.log"; }
  logins=$(step_log parallel-reads | grep -c " Accepted publickey for remote .* $DAEMON_FP\$")
  drops=$(step_log parallel-reads | grep -ci 'maxstartups')
  log "parallel reads: the daemon logged in $logins times, sshd dropped $drops connections"
  if step_log parallel-reads | grep -q . && [ "$logins" -lt 10 ] && [ "$drops" = 0 ]; then
    echo "PASS  parallel reads: daemon logins under MaxStartups, none dropped" | tee -a "$OUT/e2e.log"
  else
    echo "FAIL  parallel reads: daemon logins under MaxStartups, none dropped" | tee -a "$OUT/e2e.log"
    failed+=("parallel-reads-logins")
  fi
fi

echo
grep -c '^PASS' "$OUT/e2e.log" | xargs printf "%s checks passed ($PROTO)\\n"
if [ ${#failed[@]} -gt 0 ]; then
  echo "FAILED phases: ${failed[*]}"
  grep '^FAIL' "$OUT/e2e.log"
  exit 1
fi
echo "All phases passed ($PROTO)."
