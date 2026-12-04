#!/bin/bash
# Cut vagrant's connections to the remote (SFTP on localhost), as root.
# Existing connections are reset too, so the daemon notices at once.
set -euo pipefail
nft list table inet fetchmount_test > /dev/null 2>&1 || nft -f - <<'NFT'
table inet fetchmount_test {
  chain out {
    type filter hook output priority 0;
    meta skuid 1000 ip daddr 127.0.0.1 tcp dport 22 reject with tcp reset
  }
}
NFT
ss -K dst 127.0.0.1 dport = 22 > /dev/null 2>&1 || true
