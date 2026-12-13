#!/bin/bash
# fake_link.sh <folder> <title>: adds a Google Docs link file,
# ~/Cloud/<folder>/<title>.gdoc, to the work profile's database, as the
# Drive extension lists one (PLAN.md §11.1). The scenarios' remote is SFTP,
# which has no link files, and the file managers only need its status. The
# daemon may write the database meanwhile (WAL, busy timeout). It is a
# stub that isn't on the remote, so the next listing removes it again:
# pause the daemon first. <folder> is a top-level folder; names without
# quotes.
set -euo pipefail
db=~/.local/state/fetchmount/work/meta.db
folder=$1 title=$2
q() { sqlite3 -cmd '.timeout 10000' "$db" "$1"; }
parent=$(q "SELECT id FROM nodes WHERE parent_id = 1 AND name = '$folder'")
[ -n "$parent" ] || { echo "no folder $folder" >&2; exit 1; }
content="'[fetchmount Link]' || char(10) || 'Name=$title' || char(10) ||
  'URL=https://docs.google.com/document/d/fetchmount-test/edit' || char(10) || 'RemoteId=fetchmount-test' || char(10)"
now=$(date +%s%N)
q "INSERT INTO nodes(parent_id, name, remote_name, remote_id, kind, state, size, mtime, mode,
                     remote_size, remote_mtime, link, link_ext)
   VALUES($parent, '$title.gdoc', '$title.docx', 'fetchmount-test', 'file', 'stub', length($content), $now, 292,
          length($content), $now, CAST($content AS BLOB), '.gdoc')"
