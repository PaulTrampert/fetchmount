#!/bin/bash
# S0: link files on Plasma: MIME-typed (.gdoc) from Dolphin, and terminal openers for both styles.
dolphin_open() {  # dir typeahead
  pkill -x dolphin; sleep 0.5; : > ~/opened-urls.log
  insession setsid dolphin --new-window "$1" >/dev/null 2>&1 < /dev/null &
  sleep 3; /vagrant/spike/keys.sh type "$2"; sleep 0.5; /vagrant/spike/keys.sh enter; sleep 3
  printf 'dolphin  %-34s url=[%s]\n' "${1#$HOME/}/$2*" "$(cut -d' ' -f2 ~/opened-urls.log)"
}
dolphin_open "$HOME/Cloud/Docs/.." "Quarterly Plan.gdoc"
pkill -x dolphin
for f in "$HOME/Cloud/Quarterly Plan.gdoc.desktop" "$HOME/Cloud/Quarterly Plan.gdoc"; do
  for cmd in "xdg-open" "gio open" "kioclient exec"; do
    : > ~/opened-urls.log; pkill -f "/usr/bin/kwrite" 2>/dev/null
    insession $cmd "$f" >/dev/null 2>&1; sleep 2.5
    ed=$(pgrep -fa "kwrite|kate|gnome-text-editor" | head -1 | awk '{print $2}')
    printf '%-15s %-34s url=[%s] editor=[%s]\n' "$cmd" "${f#$HOME/}" "$(cut -d' ' -f2 ~/opened-urls.log)" "$ed"
  done
done
