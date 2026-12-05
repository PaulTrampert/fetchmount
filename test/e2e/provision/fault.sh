#!/bin/bash
# Server-side faults for the e2e test (PLAN.md §8.9), run as root:
#   fault.sh refuse|tarpit|clear <client-ip> [port]
# port is the protocol's (22 for SFTP, 8080 for WebDAV). Both faults also
# end the client's sessions, as a server restart would: the SFTP sessions
# are killed, and so is the WebDAV server (systemd starts it again). They only affect traffic from the client over the internal
# network; `vagrant ssh` (NAT adapter) keeps working.
set -euo pipefail
mode=$1 client=${2:-192.168.77.11} port=${3:-22}

# cut_client: end every connection from the client to the port, and wait
# until none is left. The fault rules decide only what happens to new
# connections (the tarpit's redirect) or to later packets, and killing the
# user's processes misses a connection that is still logging in: it becomes
# the user's after pkill, and the client goes on using it (#89). Closing
# the sockets themselves doesn't depend on that timing.
cut_client() {
  pkill -u remote || true
  local i
  for i in $(seq 50); do
    ss -K -tn dst "$client" "( sport = :$port )" > /dev/null 2>&1 || true
    [ -z "$(ss -Htn dst "$client" "( sport = :$port )")" ] && return 0
    sleep 0.1
  done
  echo "fault.sh: connections from $client to port $port still open" >&2
  ss -tn dst "$client" "( sport = :$port )" >&2
  return 1
}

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
  cut_client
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
  # Redirected connections must find it listening, or they are refused.
  for _ in $(seq 50); do
    [ -n "$(ss -Hltn "( sport = :2222 )")" ] && break
    sleep 0.1
  done
  [ -n "$(ss -Hltn "( sport = :2222 )")" ] || { echo "fault.sh: the tarpit isn't listening" >&2; exit 1; }
  nft add table inet fetchmount_e2e
  nft add chain inet fetchmount_e2e pre '{ type nat hook prerouting priority -100; }'
  nft add rule inet fetchmount_e2e pre ip saddr "$client" tcp dport "$port" redirect to :2222
  cut_client
  ;;
clear) clear ;;
*) echo "usage: $0 refuse|tarpit|clear [client-ip] [port]" >&2; exit 2 ;;
esac
