#!/bin/bash
# S0: does Nautilus launch Type=Link .desktop files? Matrix over FUSE/non-FUSE,
# exec bit and gvfs metadata::trusted; plus terminal openers.
closeeditor() { pkill -f "/usr/bin/gnome-text-editor" 2>/dev/null; pkill -x gnome-text-edit 2>/dev/null; sleep 0.5; }
editor() { pgrep -f "/usr/bin/gnome-text-editor" >/dev/null && echo "TEXT-EDITOR" || echo "-"; }
trial() {  # label path
  closeeditor; : > ~/opened-urls.log
  /vagrant/spike/nautilus_open.sh "$2" 3 >/dev/null
  printf '%-40s url=[%s] editor=%s\n' "$1" "$(cut -d' ' -f2 ~/opened-urls.log | tr '\n' ' ')" "$(editor)"
}
trust() { insession gio set -t string "$1" metadata::trusted true && insession gio info -a metadata::trusted "$1" | tail -1 | sed 's/^ */    /'; }

trial "FUSE 0644"                       "$HOME/Cloud/Quarterly Plan.gdoc.desktop"
trial "FUSE 0755"                       "$HOME/CloudExec/Quarterly Plan.gdoc.desktop"
trust "$HOME/Cloud/Budget.gsheet.desktop"
trial "FUSE 0644 + metadata::trusted"   "$HOME/Cloud/Budget.gsheet.desktop"
trust "$HOME/CloudExec/Budget.gsheet.desktop"
trial "FUSE 0755 + metadata::trusted"   "$HOME/CloudExec/Budget.gsheet.desktop"
trial "local 0644"                      "$HOME/LocalCtl/Quarterly Plan.gdoc.desktop"
chmod +x "$HOME/LocalCtl/Budget.gsheet.desktop"; trust "$HOME/LocalCtl/Budget.gsheet.desktop"
trial "local 0755 + metadata::trusted"  "$HOME/LocalCtl/Budget.gsheet.desktop"
closeeditor; insession nautilus -q

echo "--- terminal openers on FUSE 0644"
f="$HOME/Cloud/Quarterly Plan.gdoc.desktop"
for cmd in "gio open" "xdg-open" "gio launch"; do
  closeeditor; : > ~/opened-urls.log
  out=$(insession $cmd "$f" 2>&1); sleep 2
  printf '%-12s url=[%s] editor=%s %s\n' "$cmd" "$(cut -d' ' -f2 ~/opened-urls.log)" "$(editor)" "$out"
done
closeeditor
echo "mime: $(insession xdg-mime query filetype "$f")  default handler: $(insession xdg-mime query default application/x-desktop)"
