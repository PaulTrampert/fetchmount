#!/bin/bash
# Undo offline.sh, as root.
nft delete table inet fetchmount_test 2> /dev/null || true
