#!/bin/bash
# Server-side faults for the e2e test (PLAN.md §8.9), run as root:
#   fault.sh refuse|tarpit|clear <client-ip> [port]
# port is the protocol's (22 for SFTP, 8080 for WebDAV). Both faults also
# end the client's sessions, as a server restart would: the SFTP sessions
# are killed, and so is the WebDAV server (systemd starts it again). They only affect traffic from the client over the internal
# network; `vagrant ssh` (NAT adapter) keeps working.
set -euo pipefail
mode=$1 client=${2:-192.168.77.11} port=${3:-22}

clear() {
  nft delete table inet fetchmount_e2e 2> /dev/null || true
  systemctl stop fetchmount-tarpit 2> /dev/null || true
  systemctl reset-failed fetchmount-tarpit 2> /dev/null || true
}

case $mode in
refuse) # case 4: the server is up, but nothing answers on the port.
  clear
  nft add table inet fetchmount_e2e
  nft add chain inet fetchmount_e2e in '{ type filter hook input priority -10; }'
  nft add rule inet fetchmount_e2e in ip saddr "$client" tcp dport "$port" reject with tcp reset
  pkill -u remote || true
  ;;
tarpit) # case 5: the server accepts connections and never says anything.
  clear
  systemd-run -q --unit=fetchmount-tarpit python3 -c '
import socket
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("", 2222))
s.listen(64)
held = []
while True:
    held.append(s.accept())
'
  nft add table inet fetchmount_e2e
  nft add chain inet fetchmount_e2e pre '{ type nat hook prerouting priority -100; }'
  nft add rule inet fetchmount_e2e pre ip saddr "$client" tcp dport "$port" redirect to :2222
  pkill -u remote || true
  ;;
clear) clear ;;
*) echo "usage: $0 refuse|tarpit|clear [client-ip] [port]" >&2; exit 2 ;;
esac
