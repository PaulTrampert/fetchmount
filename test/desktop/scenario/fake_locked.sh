#!/bin/bash
# fake_locked.sh <folder> <name>: adds a locked folder (one that opens only
# in the service's web interface, PLAN.md §10.2), shown as the link file
# ~/Cloud/<folder>/<name>.glink, to the work profile's database, as
# fetchmount does for OneDrive's Personal Vault. The scenarios' remote is
# SFTP, which has none. As with fake_link.sh, the next listing removes it
# again: pause the daemon first. <folder> is a top-level folder; names
# without quotes.
set -euo pipefail
db=~/.local/state/fetchmount/work/meta.db
folder=$1 name=$2
q() { sqlite3 -cmd '.timeout 10000' "$db" "$1"; }
parent=$(q "SELECT id FROM nodes WHERE parent_id = 1 AND name = '$folder'")
[ -n "$parent" ] || { echo "no folder $folder" >&2; exit 1; }
content="'[fetchmount Link]' || char(10) || 'Name=$name' || char(10) || 'Open=online' || char(10)"
now=$(date +%s%N)
q "INSERT INTO nodes(parent_id, name, remote_name, remote_id, kind, state, size, mtime, mode,
                     remote_size, remote_mtime, link, link_ext, locked)
   VALUES($parent, '$name.glink', '$name', 'b!fetchmount-test#1', 'file', 'stub', length($content), $now, 292,
          length($content), $now, CAST($content AS BLOB), '.glink', 1)"
