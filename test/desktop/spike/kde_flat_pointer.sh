#!/bin/bash
# Plasma: flat acceleration for the ydotool virtual pointer (run via insession).
for d in $(busctl --user get-property org.kde.KWin /org/kde/KWin/InputDevice org.kde.KWin.InputDeviceManager devicesSysNames | grep -o 'event[0-9]*'); do
  if busctl --user get-property org.kde.KWin /org/kde/KWin/InputDevice/$d org.kde.KWin.InputDevice name | grep -q ydotool; then
    busctl --user set-property org.kde.KWin /org/kde/KWin/InputDevice/$d org.kde.KWin.InputDevice pointerAccelerationProfileFlat b true
    busctl --user set-property org.kde.KWin /org/kde/KWin/InputDevice/$d org.kde.KWin.InputDevice pointerAcceleration d 0
    echo "flat: $d"
  fi
done
