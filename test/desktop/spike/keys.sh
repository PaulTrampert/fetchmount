#!/bin/bash
# Type text / press keys in the focused window via ydotool (uinput, works on Wayland).
#   keys.sh type "Quarterly"   keys.sh enter   keys.sh esc   keys.sh key 28
export YDOTOOL_SOCKET=/run/ydotoold.sock
case "$1" in
  type)  ydotool type --key-delay 30 "$2" ;;
  enter) ydotool key 28:1 28:0 ;;
  esc)   ydotool key 1:1 1:0 ;;
  tab)   ydotool key 15:1 15:0 ;;
  key)   shift; ydotool key "$@" ;;
esac
