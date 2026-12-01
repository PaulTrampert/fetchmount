#!/bin/bash
# S0: MIME-typed link files on GNOME, from Nautilus and the terminal.
closeeditor() { pkill -f "/usr/bin/gnome-text-editor" 2>/dev/null; sleep 0.5; }
editor() { pgrep -f "/usr/bin/gnome-text-editor" >/dev/null && echo "TEXT-EDITOR" || echo "-"; }
for p in "$HOME/Cloud/Quarterly Plan.gdoc" "$HOME/Cloud/Budget.gsheet" "$HOME/LocalCtl/Quarterly Plan.gdoc"; do
  closeeditor; : > ~/opened-urls.log
  /vagrant/spike/nautilus_open.sh "$p" 3 >/dev/null
  printf 'nautilus %-38s url=[%s] editor=%s\n' "${p#$HOME/}" "$(cut -d' ' -f2 ~/opened-urls.log)" "$(editor)"
done
f="$HOME/Cloud/Quarterly Plan.gdoc"
for cmd in "gio open" "xdg-open"; do
  closeeditor; : > ~/opened-urls.log; insession $cmd "$f" >/dev/null 2>&1; sleep 2
  printf '%-8s %-38s url=[%s] editor=%s\n' "$cmd" "Cloud/Quarterly Plan.gdoc" "$(cut -d' ' -f2 ~/opened-urls.log)" "$(editor)"
done
