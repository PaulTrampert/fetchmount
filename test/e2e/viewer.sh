#!/bin/bash
# Stand-in application registered for text/plain and text/markdown in the
# client VM. xdg-open runs it; it records the path and a copy of what it read.
set -eu
out=~/viewer-out
mkdir -p "$out"
printf '%s\n' "$1" >> "$out/opened.log"
cat -- "$1" > "$out/$(basename -- "$1")"
