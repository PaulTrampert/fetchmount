#!/bin/bash
# A pointer that moves like a person's, for recorded demos:
#   pointer.sh move X Y | click X Y | dclick X Y | rclick X Y | reset
# Remembers where it is (/tmp/demo-pointer) and glides there in small
# relative steps. Needs flat acceleration (spike/kde_flat_pointer.sh).
export YDOTOOL_SOCKET=/run/ydotoold.sock
state=/tmp/demo-pointer
cmd=$1
if [ "$cmd" = reset ] || [ ! -f "$state" ]; then
  ydotool mousemove --absolute -x 0 -y 0 > /dev/null; sleep 0.2
  echo "0 0" > "$state"
  [ "$cmd" = reset ] && exit 0
fi
read -r x y < "$state"
tx=$2 ty=$3
steps=20
for i in $(seq 1 $steps); do
  nx=$((x + (tx - x) * i / steps)) ny=$((y + (ty - y) * i / steps))
  ydotool mousemove -x $((nx - ${px:-$x})) -y $((ny - ${py:-$y})) > /dev/null
  px=$nx py=$ny
  sleep 0.015
done
echo "$tx $ty" > "$state"
sleep 0.25
case $cmd in
click) ydotool click 0xC0 > /dev/null ;;
dclick) ydotool click -r 2 -D 60 0xC0 > /dev/null ;;
rclick) ydotool click 0xC1 > /dev/null ;;
esac
