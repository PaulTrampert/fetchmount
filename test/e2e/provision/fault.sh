#!/bin/bash
# Server-side faults for the e2e test (PLAN.md §8.9), run as root:
#   fault.sh refuse|tarpit|clear <client-ip>
# Both faults also end the client's SFTP sessions, as a server restart
# would. They only affect traffic from the client over the internal
# network; `vagrant ssh` (NAT adapter) keeps working.
set -euo pipefail
mode=$1 client=${2:-192.168.77.11}

clear() {
  nft delete table inet cloudfs_e2e 2> /dev/null || true
  systemctl stop cloudfs-tarpit 2> /dev/null || true
  systemctl reset-failed cloudfs-tarpit 2> /dev/null || true
}

case $mode in
refuse) # case 4: the server is up, but nothing answers on port 22.
  clear
  nft add table inet cloudfs_e2e
  nft add chain inet cloudfs_e2e in '{ type filter hook input priority -10; }'
  nft add rule inet cloudfs_e2e in ip saddr "$client" tcp dport 22 reject with tcp reset
  pkill -u remote || true
  ;;
tarpit) # case 5: the server accepts connections and never says anything.
  clear
  systemd-run -q --unit=cloudfs-tarpit python3 -c '
import socket
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("", 2222))
s.listen(64)
held = []
while True:
    held.append(s.accept())
'
  nft add table inet cloudfs_e2e
  nft add chain inet cloudfs_e2e pre '{ type nat hook prerouting priority -100; }'
  nft add rule inet cloudfs_e2e pre ip saddr "$client" tcp dport 22 redirect to :2222
  pkill -u remote || true
  ;;
clear) clear ;;
*) echo "usage: $0 refuse|tarpit|clear [client-ip]" >&2; exit 2 ;;
esac
