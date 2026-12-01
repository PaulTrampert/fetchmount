#!/bin/bash
# Make urlspy the default https/http handler for user vagrant.
set -e
mkdir -p ~/.local/share/applications
cat > ~/.local/share/applications/urlspy.desktop <<INI
[Desktop Entry]
Type=Application
Name=URL spy (fake browser)
Exec=/vagrant/spike/urlspy.sh %u
MimeType=x-scheme-handler/http;x-scheme-handler/https;text/html;
NoDisplay=true
INI
xdg-mime default urlspy.desktop x-scheme-handler/https x-scheme-handler/http text/html
update-desktop-database ~/.local/share/applications 2>/dev/null || true
: > ~/opened-urls.log
xdg-mime query default x-scheme-handler/https
