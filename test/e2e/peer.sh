#!/bin/bash
# The second machine of the M2 conflict tests (PLAN.md §14), run on the
# server VM as `vagrant`:
#
#   peer.sh <step>
#
# It runs its own fetchmountd (profile `peer`, mounted at ~/Cloud) on the same
# remote as the client, over SFTP to localhost, and edits through that
# mount, as a person on another computer would. Prints PASS/FAIL lines
# like scenario.sh.
set -uo pipefail

PROFILE=peer
MNT=~/Cloud
UNIT=fetchmountd@$PROFILE
S=$MNT/Shared

fails=0
pass() { printf 'PASS  peer: %s\n' "$*"; }
fail() { printf 'FAIL  peer: %s\n' "$*"; fails=$((fails + 1)); }
check() {
  local desc=$1; shift
  if "$@"; then pass "$desc"; else fail "$desc"; fi
}
now() { date +%s.%N; }
lt() { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a < b) }'; }
eventually() {
  local t0=$(now) limit=$1; shift
  while ! "$@" 2> /dev/null; do
    lt "$(awk -v a="$(now)" -v b="$t0" 'BEGIN { print a - b }')" "$limit" || return 1
    sleep 0.5
  done
}
is() { [ "$(cat "$1" 2>/dev/null)" = "$2" ]; }
# On the remote itself (the data directory belongs to `remote`).
remote_is() { [ "$(sudo cat "/home/remote/data/$1" 2>/dev/null)" = "$2" ]; }
remote_gone() { ! sudo test -e "/home/remote/data/$1"; }
copy() { compgen -G "$S/doc (conflict e2e-client *).txt" | head -1; }
has_copy() { [ -n "$(copy)" ]; } # for eventually: re-checked every try
no_copy() { [ -z "$(copy)" ]; }

step=${1:?step}
echo "== peer: $step"
case $step in

setup)
  # Fresh state, the second machine's own key, and an SFTP remote that is
  # this very server.
  systemctl --user stop "$UNIT" 2> /dev/null
  fusermount3 -uz "$MNT" 2> /dev/null
  rm -rf ~/.config/fetchmount ~/.local/state/fetchmount "$MNT"
  mkdir -p ~/.ssh ~/.config/systemd/user
  [ -f ~/.ssh/peer_key ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/peer_key
  sudo grep -qF "$(cat ~/.ssh/peer_key.pub)" /home/remote/.ssh/authorized_keys ||
    sudo tee -a /home/remote/.ssh/authorized_keys < ~/.ssh/peer_key.pub > /dev/null
  ssh-keyscan -q 127.0.0.1 > ~/.ssh/known_hosts 2> /dev/null
  check "fetchmount remote add self" /opt/fetchmount/bin/fetchmount remote add self sftp host=127.0.0.1 user=remote \
    key_file=~/.ssh/peer_key shell_type=unix md5sum_command=md5sum sha1sum_command=sha1sum
  sed 's|/usr/bin/fetchmountd|/opt/fetchmount/bin/fetchmountd|' /opt/fetchmount/packaging/systemd/fetchmountd@.service \
    > ~/.config/systemd/user/fetchmountd@.service
  systemctl --user daemon-reload
  check "fetchmount init" /opt/fetchmount/bin/fetchmount init "$PROFILE" --local "$MNT" --remote self:data --no-start
  cat >> ~/.config/fetchmount/config.toml <<EOF
poll_interval = "5s"
upload_delay = "1s"
EOF
  check "daemon starts" systemctl --user start "$UNIT"
  check "sees the shared files" eventually 30 is "$S/doc.txt" "original doc"
  ;;

edit)
  # Through the mount: edit doc.txt and plan.txt, delete keep.txt, while
  # the client is offline with its own changes to the same files.
  printf "peer's edit\n" > "$S/doc.txt"
  printf "peer's plan\n" > "$S/plan.txt"
  rm "$S/keep.txt"
  check "edit reaches the remote" eventually 30 remote_is Shared/doc.txt "peer's edit"
  check "second edit reaches the remote" eventually 30 remote_is Shared/plan.txt "peer's plan"
  check "delete reaches the remote" eventually 30 remote_gone Shared/keep.txt
  ;;

after-conflict)
  # The client kept both versions; this machine sees both too.
  /opt/fetchmount/bin/fetchmount refresh "$PROFILE" > /dev/null
  check "the client's version arrives as a conflict copy" eventually 30 has_copy
  check "the copy has the client's edit" is "$(copy)" "client's edit"
  check "doc.txt still has this machine's edit" is "$S/doc.txt" "peer's edit"
  check "keep.txt is back with the client's change" eventually 30 is "$S/keep.txt" "client's keep"
  check "plan.txt keeps this machine's change" is "$S/plan.txt" "peer's plan"
  ;;

after-resolve)
  # The client chose its own version of doc.txt.
  check "doc.txt now has the client's edit" eventually 30 is "$S/doc.txt" "client's edit"
  check "the conflict copy is gone" eventually 30 no_copy
  ;;

stop)
  check "daemon stops cleanly" systemctl --user stop "$UNIT"
  ;;

*)
  echo "unknown step $step" >&2; exit 2;;
esac
echo "-- peer $step: $fails failure(s)"
[ "$fails" -eq 0 ]
