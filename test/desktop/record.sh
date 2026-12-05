#!/bin/bash
# Host-side screen recording of a test VM, for PR demos (artifacts/<vm>/):
#   ./record.sh start plasma            start recording the VM's screen
#   ./record.sh stop plasma <name> [crop]
# stop writes <name>.mp4 (the whole screen, H.264, real timing) and
# <name>.gif (10 fps, 960 px wide at most). crop, ffmpeg's w:h:x:y,
# applies to the GIF only. To redo just the GIF from an existing mp4:
#   ./record.sh gif plasma <name> [crop] [start-second]
#
# Frames are VirtualBox screenshots taken back to back (about 7 a second),
# each timed as it was taken: VirtualBox's own recording garbles every
# region that changes on this setup (VirtualBox 7.2, VMSVGA).
set -euo pipefail
cmd=$1 vm=$2
out="$(cd "$(dirname "$0")" && pwd)/artifacts/$vm"
frames="$out/.frames"
mkdir -p "$out"
case $cmd in
start)
  id=$(cat "$(dirname "$0")/.vagrant/machines/$vm/virtualbox/id")
  rm -rf "$frames"
  mkdir -p "$frames"
  (
    i=0
    while [ ! -f "$frames/stop" ]; do
      f=$(printf '%05d' $i)
      VBoxManage controlvm "$id" screenshotpng "$frames/$f.png" 2> /dev/null &&
        date +%s.%N > "$frames/$f.t"
      i=$((i + 1))
    done
  ) > /dev/null 2>&1 &
  echo $! > "$frames/pid"
  ;;
stop)
  name=$3 crop=${4:-}
  touch "$frames/stop"
  while kill -0 "$(cat "$frames/pid")" 2> /dev/null; do sleep 0.1; done
  # The concat demuxer's list: each frame shown until the next was taken.
  list="$frames/list.txt"
  : > "$list"
  prev="" prevt=""
  for t in "$frames"/*.t; do
    png=${t%.t}.png
    [ -f "$png" ] || continue
    now=$(cat "$t")
    if [ -n "$prev" ]; then
      printf "file '%s'\nduration %s\n" "$prev" "$(awk -v a="$now" -v b="$prevt" 'BEGIN {printf "%.3f", a - b}')" >> "$list"
    fi
    prev=$png prevt=$now
  done
  printf "file '%s'\nduration 1\nfile '%s'\n" "$prev" "$prev" >> "$list"
  ffmpeg -loglevel error -y -f concat -safe 0 -i "$list" -vf fps=25 -an \
    -c:v libx264 -crf 18 -preset slow -pix_fmt yuv420p -movflags +faststart "$out/$name.mp4"
  rm -rf "$frames"
  "$0" gif "$vm" "$name" "$crop"
  ;;
gif)
  name=$3 crop=${4:-} ss=${5:-0}
  filters="fps=10,scale='min(960,iw)':-2:flags=lanczos"
  [ -n "$crop" ] && filters="crop=$crop,$filters"
  gif=$(mktemp -d)
  ffmpeg -loglevel error -ss "$ss" -i "$out/$name.mp4" -vf "$filters" "$gif/f%04d.png"
  gifski --quiet --fps 10 --quality 85 -o "$out/$name.gif" "$gif"/f*.png
  rm -rf "$gif"
  ls -la "$out/$name.mp4" "$out/$name.gif"
  ;;
esac
