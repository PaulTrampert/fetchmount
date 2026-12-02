#!/bin/bash
# Undo offline.sh, as root.
nft delete table inet cloudfs_test 2> /dev/null || true
