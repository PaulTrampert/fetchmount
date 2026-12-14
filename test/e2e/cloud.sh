#!/bin/bash
# Manual check against a real cloud remote (PLAN.md §14, M4), run inside the
# e2e client VM as `vagrant`, with the `rclone` program installed there (it
# plays the other client) and the remote set up by hand (README.md):
#
#   cloud.sh <remote:folder> run      # e.g. od:cloud-fs-sandbox
#   cloud.sh <remote:folder> later    # once the daemon has run past its token's expiry
#   cloud.sh <remote:folder> stop
#
# The sandbox folders on the user's clouds kept their names from before the
# project was renamed: use those, never a new folder at the top.
#
# Everything happens in <remote:folder>/fetchmount-check, which `run` empties
# first; nothing else in the remote is touched. The profile is named after
# the remote (cloud-<name>) and mounted at ~/Cloud-<name>.
# No pipefail: checks pipe into `grep -q`, which exits at the first match,
# and the writer's SIGPIPE would turn a match into a failure.
set -u

SPEC=${1:?remote:folder}
STEP=${2:?run|later|stop}
NAME=${SPEC%%:*}
REMOTE=$SPEC/fetchmount-check
PROFILE=cloud-$NAME
MNT=$HOME/Cloud-$NAME
UNIT=fetchmountd@$PROFILE
WORK=$HOME/cloud-work/$NAME
# The daemon's copy of the remote (imported from rclone's, which the rclone
# program here keeps using): the one whose token the daemon refreshes.
CONF=$HOME/.config/fetchmount/remotes.conf
mkdir -p "$WORK"

fails=0
pass() { printf 'PASS  %s\n' "$*"; }
fail() { printf 'FAIL  %s\n' "$*"; fails=$((fails + 1)); }
check() { local d=$1; shift; if "$@"; then pass "$d"; else fail "$d"; fi; }
eventually() { # eventually <seconds> <command...>
  local end=$((SECONDS + $1)); shift
  until "$@"; do [ $SECONDS -ge $end ] && return 1; sleep 2; done
}
took() { # took <description> <seconds> <command...>: eventually, reporting the time
  local d=$1 t=$2 t0=$SECONDS; shift 2
  if eventually "$t" "$@"; then pass "$d (after $((SECONDS - t0))s)"; else fail "$d (not within ${t}s)"; fi
}
finish() { echo "-- $STEP: $fails failure(s)"; [ "$fails" -eq 0 ]; exit; }

# The other client: rclone straight to the cloud.
r_is() { [ "$(rclone cat "$REMOTE/$1" 2> /dev/null)" = "$2" ]; }   # r_is <path> <content>
r_dir() { local d; d=$(dirname "$1"); if [ "$d" = . ]; then echo "$REMOTE"; else echo "$REMOTE/$d"; fi; }   # OneDrive can't list "dir/."
r_has() { rclone lsf "$(r_dir "$1")" 2> /dev/null | grep -qxF "$(basename "$1")"; }
r_gone() { ! r_has "$1"; }
r_names() { rclone lsf "$REMOTE/$1" 2> /dev/null | sort | tr '\n' ' '; }
# Through the mount.
l_is() { [ "$(cat "$MNT/$1" 2> /dev/null)" = "$2" ]; }
l_has() { [ -e "$MNT/$1" ]; }
l_gone() { [ ! -e "$MNT/$1" ]; }
status_of() { fetchmount status "$MNT/$1" 2> /dev/null | awk '{print $1}'; }
no_conflict_copy() { ! ls "$MNT/$1" 2> /dev/null | grep -q 'conflict'; }
has_conflict_copy() { ls "$MNT/$1" 2> /dev/null | grep -q '(conflict '; }
mounted() { findmnt -n -o FSTYPE "$MNT" | grep -qx 'fuse.fetchmount'; }
# The remote's OAuth token is a secret: these never print it, only its
# expiry time and a digest of the access token (to see that it changed).
token_info() { # token_info expiry|digest
  python3 - "$CONF" "$NAME" "$1" << 'PY'
import configparser, hashlib, json, sys
c = configparser.RawConfigParser(); c.read(sys.argv[1])
tok = json.loads(c[sys.argv[2]].get("token", "{}") or "{}")
if sys.argv[3] == "expiry":
    print(tok.get("expiry", ""))
elif tok.get("access_token"):
    print(hashlib.sha256(tok["access_token"].encode()).hexdigest()[:12])
PY
}
expire_token() { # makes the stored token look expired, so the next start refreshes it
  python3 - "$CONF" "$NAME" << 'PY'
import json, re, sys
path, name = sys.argv[1:]
text = open(path).read()
sec = re.search(r"(?ms)^\[" + re.escape(name) + r"\]\n.*?(?=^\[|\Z)", text)
line = re.search(r"(?m)^token = (.*)$", sec.group(0))
tok = json.loads(line.group(1)); tok["expiry"] = "2000-01-01T00:00:00Z"
new = sec.group(0).replace(line.group(0), "token = " + json.dumps(tok, separators=(",", ":")))
open(path, "w").write(text.replace(sec.group(0), new))
PY
}
backend() { rclone listremotes --long | awk -v n="$NAME:" '$1 == n {print $2}'; }
has_feed() { journalctl --user -u "$UNIT" --since "$journal_since" --no-pager -o cat | grep "reading the remote's change feed" > /dev/null; }
case_insensitive() { journalctl --user -u "$UNIT" --no-pager | grep -q 'remote traits.*case_insensitive=true'; }

remove_profile() {
  fetchmount profile remove "$PROFILE" --force --delete-files --yes > /dev/null 2>&1
  systemctl --user stop "$UNIT" 2> /dev/null
  fusermount3 -uz "$MNT" 2> /dev/null
  rm -rf "$HOME/.local/state/fetchmount/$PROFILE" "$MNT"
}

echo "== $SPEC: $STEP"
case $STEP in
run)
  # --- fresh start: seed the cloud folder as another client would
  remove_profile
  rclone purge "$REMOTE" 2> /dev/null
  head -c 20M /dev/urandom > "$WORK/big.bin"
  sha_big=$(sha256sum < "$WORK/big.bin" | cut -d' ' -f1)
  echo "$sha_big" > "$WORK/big.sha"
  check "seed the remote" sh -c "
    echo hello | rclone rcat '$REMOTE/docs/readme.txt' &&
    echo notes | rclone rcat '$REMOTE/docs/notes.md' &&
    echo mixed | rclone rcat '$REMOTE/Mixed Case.TXT' &&
    echo shared | rclone rcat '$REMOTE/shared.txt' &&
    rclone mkdir '$REMOTE/Photos' &&
    rclone copyto '$WORK/big.bin' '$REMOTE/big.bin'"
  journal_since=$(date '+%Y-%m-%d %H:%M:%S')

  # The remote was set up by hand with rclone (README.md): fetchmount gets a
  # copy of its own, the first time.
  fetchmount remote show "$NAME" > /dev/null 2>&1 ||
    check "fetchmount remote import $NAME" fetchmount remote import "$NAME"
  check "fetchmount init" fetchmount init "$PROFILE" --local "$MNT" --remote "$REMOTE" --no-start
  cat >> ~/.config/fetchmount/config.toml << EOF
poll_interval = "20s"
upload_delay = "1s"
EOF
  check "daemon starts" systemctl --user start "$UNIT"
  check "mounted" mounted

  # --- browsing and downloads
  check "listing" test "$(ls "$MNT" | LC_ALL=C sort | tr '\n' ' ')" = "Mixed Case.TXT Photos big.bin docs shared.txt "
  check "big.bin size" test "$(stat -c %s "$MNT/big.bin")" = 20971520
  check "big.bin is cloud-only" test "$(status_of big.bin)" = cloud-only
  check "reading a stub downloads it" l_is docs/readme.txt hello
  check "big.bin content" test "$(sha256sum < "$MNT/big.bin" | cut -d' ' -f1)" = "$sha_big"
  check "big.bin is local now" test "$(status_of big.bin)" = local

  # --- local changes reach the cloud
  echo new > "$MNT/new.txt"
  took "new file uploaded" 60 r_is new.txt new
  echo "hello, edited" > "$MNT/docs/readme.txt"
  took "edit uploaded" 60 r_is docs/readme.txt "hello, edited"
  mv "$MNT/docs/notes.md" "$MNT/docs/notes-renamed.md"
  took "rename on the cloud" 60 sh -c "r_has() { rclone lsf '$REMOTE/docs' | grep -qxF \"\$1\"; }; r_has notes-renamed.md && ! r_has notes.md"
  mv "$MNT/Mixed Case.TXT" "$MNT/mixed case.txt"
  took "change of case on the cloud" 60 sh -c "rclone lsf '$REMOTE' | grep -qxF 'mixed case.txt' && ! rclone lsf '$REMOTE' | grep -qxF 'Mixed Case.TXT'"
  check "  ... content kept" r_is "mixed case.txt" mixed
  if case_insensitive; then
    pass "remote reported as case-insensitive"
    check "NEW.TXT next to new.txt refused" sh -c "! { echo x > '$MNT/NEW.TXT'; } 2> '$WORK/err' && grep -q 'File exists' '$WORK/err'"
  else
    pass "remote is case-sensitive"
    echo upper > "$MNT/NEW.TXT"
    took "NEW.TXT next to new.txt, both on the cloud" 60 sh -c "rclone cat '$REMOTE/NEW.TXT' | grep -qx upper && rclone cat '$REMOTE/new.txt' | grep -qx new"
  fi
  mkdir "$MNT/Empty"
  took "empty directory on the cloud" 60 sh -c "rclone lsf --dirs-only '$REMOTE' | grep -qx 'Empty/'"
  mv "$MNT/docs" "$MNT/documents"
  took "directory rename on the cloud" 90 sh -c "rclone cat '$REMOTE/documents/readme.txt' | grep -qx 'hello, edited' && ! rclone lsf --dirs-only '$REMOTE' | grep -qx 'docs/'"
  rm "$MNT/new.txt"
  rmdir "$MNT/Photos"
  took "deletes on the cloud" 60 sh -c "! rclone lsf '$REMOTE' | grep -qxE 'new.txt|Photos/'"
  check "nothing pending" test -z "$(fetchmount status "$MNT" | awk '$1 == "pending-upload"')"

  # --- the other client changes the cloud (no `fetchmount refresh`: change
  # notifications or polling every 20 s)
  echo "from the cloud" | rclone rcat "$REMOTE/remote-new.txt"
  took "file added on the cloud appears" 120 l_has remote-new.txt
  echo "changed in the cloud" | rclone rcat "$REMOTE/documents/readme.txt"
  took "downloaded file changed on the cloud is updated" 120 l_is documents/readme.txt "changed in the cloud"
  if has_feed; then
    pass "reading the service's change feed"
  else
    echo "INFO  no change feed for this remote: path-based notifications or polling"
  fi
  # A delete, a move and a rename made in the cloud (PLAN.md M7b: by item
  # ID, within about a minute; the time each took is reported). With a
  # change feed, moved files keep their downloads.
  rclone deletefile "$REMOTE/shared.txt"
  took "file deleted on the cloud goes" 120 l_gone shared.txt
  check "remote-new.txt downloaded" l_is remote-new.txt "from the cloud"
  rclone moveto "$REMOTE/remote-new.txt" "$REMOTE/remote-moved.txt"
  took "file renamed on the cloud follows" 120 sh -c "test -e '$MNT/remote-moved.txt' && ! test -e '$MNT/remote-new.txt'"
  rclone mkdir "$REMOTE/Archive"
  rclone moveto "$REMOTE/remote-moved.txt" "$REMOTE/Archive/remote-moved.txt"
  took "file moved on the cloud follows" 120 sh -c "test -e '$MNT/Archive/remote-moved.txt' && ! test -e '$MNT/remote-moved.txt'"
  rclone moveto "$REMOTE/documents" "$REMOTE/Archive/docs"
  took "folder moved and renamed on the cloud follows" 120 sh -c "test -e '$MNT/Archive/docs/readme.txt' && ! test -e '$MNT/documents'"
  if has_feed; then
    check "  ... the moved file is still downloaded" test "$(status_of Archive/remote-moved.txt)" = local
    check "  ... and the file in the moved folder" test "$(status_of Archive/docs/readme.txt)" = local
  fi
  rclone purge "$REMOTE/Archive/docs"
  took "folder deleted on the cloud goes" 120 l_gone Archive/docs

  # Restart: with a feed, the daemon resumes from its stored position
  # instead of listing everything; a change made while it was down arrives.
  if has_feed; then
    systemctl --user stop "$UNIT"
    echo "while down" | rclone rcat "$REMOTE/while-down.txt"
    rclone moveto "$REMOTE/Archive/remote-moved.txt" "$REMOTE/back.txt"
    restarted=$(date '+%Y-%m-%d %H:%M:%S')
    check "daemon restarts" systemctl --user start "$UNIT"
    took "change made while stopped arrives" 120 sh -c "test -e '$MNT/while-down.txt' && test -e '$MNT/back.txt'"
    check "  ... the file moved meanwhile is still downloaded" test "$(status_of back.txt)" = local
    check "  ... without listing everything" sh -c "! journalctl --user -u '$UNIT' --since '$restarted' --no-pager -o cat | grep 'remote listed' > /dev/null"
  fi

  # --- Google Docs (Drive): link files (PLAN.md §11.1)
  if [ "$(backend)" = drive ]; then
    gd() { rclone --drive-show-all-gdocs "$@"; }   # lists Docs under their plain title
    gx() { rclone --drive-export-formats docx "$@"; }   # finds them by export name (Plan.docx)
    gdoc_has() { gd lsf "$REMOTE/$(dirname "$1")" 2> /dev/null | grep -qxF "$(basename "$1")"; }   # by title
    gdoc_gone() { ! gdoc_has "$1"; }
    link_names() { sed -n 's/^Name=//p' "$MNT/$1" 2> /dev/null; }
    link_name_is() { [ "$(link_names "$1")" = "$2" ]; }
    doc_renamed() { gdoc_has "Annual Plan" && gdoc_gone "Quarterly Plan"; }
    echo "the plan" > "$WORK/plan.txt"
    check "a Google Doc made on Drive" rclone copyto --drive-import-formats txt --drive-export-formats txt \
      "$WORK/plan.txt" "$REMOTE/Quarterly Plan.txt"
    check "  ... (it is a Doc there)" gdoc_has "Quarterly Plan"
    took "Google Doc appears as a link file" 120 l_has "Quarterly Plan.gdoc"
    check "  ... it is a fetchmount link" test "$(head -1 "$MNT/Quarterly Plan.gdoc")" = "[fetchmount Link]"
    check "  ... that opens the document" sh -c "fetchmount open-link --print '$MNT/Quarterly Plan.gdoc' | grep -q '^https://docs.google.com/document/d/.*/edit$'"
    check "  ... it is an online-only document" test "$(status_of 'Quarterly Plan.gdoc')" = online
    check "  ... and readable" sh -c "cat '$MNT/Quarterly Plan.gdoc' > /dev/null"
    check "  ... and read-only" sh -c "! (echo x >> '$MNT/Quarterly Plan.gdoc') 2> /dev/null"
    check "  ... and isn't sniffed as a .desktop file" sh -c "file -b --mime-type '$MNT/Quarterly Plan.gdoc' | grep -qx text/plain"
    # The MIME types the package installs (desktop/links), for this user.
    if [ -f /opt/fetchmount/links/fetchmount-links.xml ]; then
      mkdir -p ~/.local/share/mime/packages
      cp /opt/fetchmount/links/fetchmount-links.xml ~/.local/share/mime/packages/
      update-mime-database ~/.local/share/mime
      check "  ... its type is a Google Doc link" sh -c "gio info -a standard::content-type '$MNT/Quarterly Plan.gdoc' | grep -q 'application/x-fetchmount-gdoc'"
      cp "$MNT/Quarterly Plan.gdoc" "$WORK/plan-copy"
      check "  ... a copy without the extension is plain text" sh -c "gio info -a standard::content-type '$WORK/plan-copy' | grep -q 'text/plain'"
    fi
    check "renaming it without its extension is refused" sh -c "! mv '$MNT/Quarterly Plan.gdoc' '$MNT/Quarterly Plan.txt' 2> /dev/null"
    check "renaming the link" mv "$MNT/Quarterly Plan.gdoc" "$MNT/Annual Plan.gdoc"
    took "  ... renames the Doc on Drive" 60 doc_renamed
    took "  ... and the link's content follows" 120 link_name_is "Annual Plan.gdoc" "Annual Plan"
    gx moveto "$REMOTE/Annual Plan.docx" "$REMOTE/Photos/Plan B.docx"
    took "a Doc moved and renamed on Drive follows" 120 sh -c "test -e '$MNT/Photos/Plan B.gdoc' && ! test -e '$MNT/Annual Plan.gdoc'"
    check "  ... with its new name inside" test "$(link_names 'Photos/Plan B.gdoc')" = "Plan B"
    check "deleting the link" rm "$MNT/Photos/Plan B.gdoc"
    took "  ... moves the Doc to Drive's trash" 60 gdoc_gone "Photos/Plan B"
  fi

  # --- OneDrive: a large upload cut off by the network carries on where it
  # stopped (an upload session kept by the daemon), and arrives whole. The
  # file appears on OneDrive only when its last byte is in.
  if [ "$(backend)" = onedrive ]; then
    since=$(date '+%Y-%m-%d %H:%M:%S')
    head -c 128M /dev/urandom > "$WORK/large.bin"
    cp "$WORK/large.bin" "$MNT/large.bin"
    # OneDrive shows an empty placeholder once the upload session starts;
    # 15 s later a few 10 MiB fragments are in, and HTTPS is cut (ssh
    # stays up).
    eventually 120 r_has large.bin || echo "SKIP  ... the upload didn't start in 2 minutes"
    sleep 15
    sudo iptables -I OUTPUT -p tcp --dport 443 -j REJECT --reject-with tcp-reset
    sleep 20
    sudo iptables -D OUTPUT -p tcp --dport 443 -j REJECT --reject-with tcp-reset
    # Whole, not OneDrive's empty placeholder for an upload in progress.
    r_size() { rclone lsjson --stat "$REMOTE/$1" 2> /dev/null | grep -Eq "\"Size\": *$2,"; }
    took "large.bin (128 MiB, cut off for 20 s) reaches the cloud" 600 r_size large.bin 134217728
    if journalctl --user -u "$UNIT" --since "$since" --no-pager -o cat | grep -q 'resuming an upload.*large.bin'; then
      pass "  ... the upload resumed"
    else
      echo "SKIP  ... no resume seen (done before the cut?)"
    fi
    check "  ... and is whole" sh -c "rclone cat '$REMOTE/large.bin' | cmp -s - '$WORK/large.bin'"
    check "  ... without a conflict" no_conflict_copy .
    rm -f "$MNT/large.bin" "$WORK/large.bin"

    # Names OneDrive won't take are refused at once, not failed on upload.
    check "a file named CON.txt is refused" sh -c "! touch '$MNT/CON.txt' 2> /dev/null"
    check "a folder named aux is refused" sh -c "! mkdir '$MNT/aux' 2> /dev/null"
    check "a name with _vti_ is refused" sh -c "! touch '$MNT/a_vti_b' 2> /dev/null"
    # The longest path OneDrive takes (364 below the drive's root) works;
    # one more character is refused.
    root=${REMOTE#*:}; seg=$(printf '%0100d' 0 | tr 0 s)
    long="$seg/$seg/$seg/$(printf "%0$((364 - ${#root} - 1 - 303))d" 0 | tr 0 n)"
    mkdir -p "$MNT/$seg/$seg/$seg"
    check "a path of 364 characters below the drive's root is fine" sh -c "echo x > '$MNT/$long'"
    took "  ... and reaches OneDrive" 120 r_is "$long" x
    too_long() { (echo x > "$MNT/$1") 2>&1 | grep -q 'too long' && ! test -e "$MNT/$1"; }
    check "  ... one more character is refused as too long" too_long "${long}n"
    rm -rf "$MNT/$seg"
  fi

  # --- conflict: both sides change the same file while syncing is paused
  echo base > "$MNT/both.txt"
  took "both.txt uploaded" 60 r_is both.txt base
  check "pause" fetchmount pause "$PROFILE"
  echo "mine" > "$MNT/both.txt"
  echo "theirs" | rclone rcat "$REMOTE/both.txt"
  check "resume" fetchmount resume "$PROFILE"
  took "conflict copy appears" 120 has_conflict_copy .
  check "  ... the cloud's version stays at both.txt" l_is both.txt theirs
  check "  ... fetchmount conflicts lists it" sh -c "fetchmount conflicts '$MNT' | grep -q both.txt"
  took "  ... the copy reaches the cloud" 60 sh -c "rclone lsf '$REMOTE' | grep -q 'both (conflict '"

  # --- token refresh (OAuth remotes): a start with an expired token
  # refreshes it and saves the new one in remotes.conf
  if [ -n "$(token_info digest 2> /dev/null)" ]; then
    systemctl --user stop "$UNIT"
    old=$(token_info digest)
    expire_token
    check "daemon restarts with an expired token" systemctl --user start "$UNIT"
    check "  ... and works" fetchmount refresh "$PROFILE"
    check "  ... a new token is saved" test "$(token_info digest)" != "$old"
    check "  ... that expires later" python3 -c "
import datetime, sys
e = datetime.datetime.fromisoformat(sys.argv[1].replace('Z', '+00:00'))
sys.exit(not e > datetime.datetime.now(datetime.timezone.utc))" "$(token_info expiry)"
    token_info expiry > "$WORK/expiry-at-start"
  fi
  journalctl --user -u "$UNIT" --since "$journal_since" --no-pager -o cat > "$WORK/daemon.log"
  check "no errors in the daemon log" sh -c "! grep -E 'level=ERROR| ERROR :' '$WORK/daemon.log'"
  echo "The daemon keeps running; after the token's expiry ($(token_info expiry 2> /dev/null)), run: $0 $SPEC later"
  ;;

later)
  # The daemon has run past the expiry of the token it started with.
  check "daemon still running" systemctl --user is-active -q "$UNIT"
  check "refresh works" fetchmount refresh "$PROFILE"
  check "token was renewed while running" test "$(token_info expiry)" != "$(cat "$WORK/expiry-at-start")"
  echo "later $(date +%s)" > "$MNT/later.txt"
  took "a new file still uploads" 60 r_is later.txt "$(cat "$MNT/later.txt")"
  echo "cloud later" | rclone rcat "$REMOTE/cloud-later.txt"
  took "a cloud change still arrives" 120 l_is cloud-later.txt "cloud later"
  ;;

stop)
  remove_profile
  rclone purge "$REMOTE" 2> /dev/null
  pass "profile removed, $REMOTE deleted"
  ;;

*) echo "usage: $0 <remote:folder> run|later|stop" >&2; exit 2 ;;
esac
finish
