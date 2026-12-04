#!/bin/bash
# Install the spike link MIME types + handler for the current user, add
# MIME-typed link files (no .desktop suffix) to the fixture remote.
set -e
chmod +x /vagrant/spike/link-mime/fetchmount-open-link
mkdir -p ~/.local/share/mime/packages ~/.local/share/applications
cp /vagrant/spike/link-mime/fetchmount-links.xml ~/.local/share/mime/packages/
update-mime-database ~/.local/share/mime
cp /vagrant/spike/link-mime/fetchmount-open-link.desktop ~/.local/share/applications/
update-desktop-database ~/.local/share/applications 2>/dev/null || true
xdg-mime default fetchmount-open-link.desktop application/x-fetchmount-gdoc application/x-fetchmount-gsheet
for d in ~/remote ~/LocalCtl; do
  sed 's/^Name=.*/Name=Quarterly Plan/' "$d/Quarterly Plan.gdoc.desktop" > "$d/Quarterly Plan.gdoc"
  sed 's/^Name=.*/Name=Budget/' "$d/Budget.gsheet.desktop" > "$d/Budget.gsheet"
done
python3 - <<PY
import json,os
p=os.path.expanduser("~/spike-status.json"); d=json.load(open(p))
d["Quarterly Plan.gdoc"]=d["Budget.gsheet"]="online-doc"
json.dump(d,open(p+".tmp","w")); os.replace(p+".tmp",p)
PY
sleep 2; ls ~/Cloud
echo "mime: $(xdg-mime query filetype ~/Cloud/'Quarterly Plan.gdoc')  default: $(xdg-mime query default application/x-fetchmount-gdoc)"
