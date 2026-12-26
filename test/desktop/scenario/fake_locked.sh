#!/bin/bash
# fake_locked.sh <folder> <name>: adds a locked folder (one that opens only
# in the service's web interface, PLAN.md §10.2), ~/Cloud/<folder>/<name>,
# to the work profile's database, as fetchmount marks OneDrive's Personal
# Vault. The scenarios' remote is SFTP, which has none. As with
# fake_link.sh, the next listing removes it again: pause the daemon first.
# <folder> is a top-level folder; names without quotes.
set -euo pipefail
db=~/.local/state/fetchmount/work/meta.db
folder=$1 name=$2
q() { sqlite3 -cmd '.timeout 10000' "$db" "$1"; }
parent=$(q "SELECT id FROM nodes WHERE parent_id = 1 AND name = '$folder'")
[ -n "$parent" ] || { echo "no folder $folder" >&2; exit 1; }
q "INSERT INTO nodes(parent_id, name, remote_id, kind, state, mtime, mode, listed, locked)
   VALUES($parent, '$name', 'b!fetchmount-test#1', 'dir', 'clean', $(date +%s%N), 493, 1, 1)"
