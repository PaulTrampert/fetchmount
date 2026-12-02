#!/bin/bash
# Fresh test data on the remote (~remote/data), as root. Scenarios change it.
set -euo pipefail
d=/home/remote/data
rm -rf "$d"
mkdir -p "$d"/{Documents,Photos,Projects/website,Shared}
cd "$d"
printf '# Quarterly report\n\nRevenue is up.\n' > Documents/report.md
printf 'Meeting notes\n- ship M3a\n- write the PR\n' > Documents/notes.txt
printf 'name,amount\nrent,1200\nfood,400\n' > Documents/budget.csv
head -c 3000000 /dev/urandom > Documents/archive.bin
for i in 1 2 3 4 5 6; do
  # Real images, so thumbnailers have work to do.
  magick -size 640x480 "plasma:" "Photos/photo-$i.jpg" 2>/dev/null ||
    convert -size 640x480 "plasma:" "Photos/photo-$i.jpg"
done
printf '<!doctype html><title>Hello</title>\n' > Projects/website/index.html
printf 'body { color: #333 }\n' > Projects/website/style.css
printf 'Shared plan v1\n' > Shared/plan.txt
printf 'Ideas\n' > Shared/ideas.txt
chown -R remote:remote "$d"
