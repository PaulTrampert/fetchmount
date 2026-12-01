#!/bin/bash
# Click at absolute screen coordinates via ydotool:  click.sh X Y [right]
# ydotool's --absolute only resets to 0,0 reliably, so reset then move
# relatively. Needs flat pointer acceleration on the ydotool device
# (GNOME: dconf accel-profile 'flat'; Plasma: spike/kde_flat_pointer.sh).
export YDOTOOL_SOCKET=/run/ydotoold.sock
ydotool mousemove --absolute -x 0 -y 0; sleep 0.2
ydotool mousemove -x "$1" -y "$2"; sleep 0.3
if [ "${3:-}" = right ]; then ydotool click 0xC1; else ydotool click 0xC0; fi
